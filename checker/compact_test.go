package checker

import (
	"fmt"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/DCchoudhury15/isowatch/history"
)

// describeAll renders anomalies with everything Compact must not change.
func describeAll(as []Anomaly) string {
	out := ""
	for _, a := range as {
		out += fmt.Sprintf("%s %v %v %d %s | %s\n", a.Kind, a.Unexpected, a.Phantom, a.SkippedVersions, a.Summary, a.Fix)
		for _, s := range a.Steps {
			out += "  " + s.String() + "\n"
		}
	}
	return out
}

// Compact drops what the checker no longer needs, and finds exactly the
// same anomalies.
func TestCompactFindsTheSame(t *testing.T) {
	mk := func() []*history.Txn {
		t1, t2 := lostUpdatePair()
		t1.Statements = []string{"SELECT balance FROM accounts WHERE id = $1", "UPDATE accounts SET balance = $1 WHERE id = $2"}
		t2.Statements = []string{"SELECT balance FROM accounts WHERE id = $1", "UPDATE accounts SET balance = $1 WHERE id = $2"}
		t2.Reads[0].Q, t2.Writes[0].Q = 0, 1
		g1, g2 := giteaPair()
		g1.ID, g2.ID = "G1", "G2" // the lost update pair uses T1 and T2
		return []*history.Txn{t1, g1, t2, g2}
	}
	var got [2]string
	for i, compact := range []bool{false, true} {
		c := New(Options{Compact: compact})
		var all []Anomaly
		for _, x := range mk() {
			all = append(all, c.Add(x)...)
		}
		got[i] = describeAll(all)
		if len(all) != 2 {
			t.Fatalf("compact %v: %d anomalies", compact, len(all))
		}
		if compact {
			for _, a := range all {
				for _, x := range a.Txns {
					if x.Reads != nil || x.Writes != nil || x.Preds != nil {
						t.Fatalf("compact keeps %+v", x)
					}
				}
			}
		}
	}
	if got[0] != got[1] {
		t.Fatalf("not compact:\n%s\ncompact:\n%s", got[0], got[1])
	}
}

// Equal statements of different transactions end up as one string.
func TestCompactSharesStatements(t *testing.T) {
	c := New(Options{Compact: true})
	var kept []*history.Txn
	for i := 0; i < 3; i++ {
		q := string([]byte("SELECT balance FROM accounts WHERE id = $1")) // a new copy each time
		x := txn(fmt.Sprint("T", i), []uint32{uint32(100 + i)}, []history.Read{rd("acct", fmt.Sprint(i), 1, 0)}, nil)
		x.Statements = []string{q}
		c.Add(x)
		kept = append(kept, x)
	}
	if unsafe.StringData(kept[0].Statements[0]) != unsafe.StringData(kept[2].Statements[0]) {
		t.Fatal("equal statements should share memory")
	}
}

// The point of Compact: once a transaction is added, nothing the checker
// keeps points into the string its history came in, so that string can
// be freed while the transaction stays in the window.
func TestCompactLetsTheHistoryGo(t *testing.T) {
	c := New(Options{Compact: true, Window: time.Hour})
	freed := make(chan struct{})
	func() {
		x, _ := giteaPair()
		js, _ := history.EncodeHistory(x)
		buf := make([]byte, len(js))
		copy(buf, js)
		runtime.SetFinalizer(&buf[0], func(*byte) { close(freed) })
		y := &history.Txn{ID: x.ID, Xids: x.Xids, Start: x.Start, Commit: x.Commit, Isolation: x.Isolation}
		if err := history.DecodeHistory(unsafe.String(&buf[0], len(buf)), y); err != nil {
			t.Fatal(err)
		}
		c.Add(y)
	}()
	for i := 0; i < 50; i++ {
		runtime.GC()
		select {
		case <-freed:
			if c.Stats().Live != 1 {
				t.Fatal("the transaction should still be in the window")
			}
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("the checker still keeps the history string")
}
