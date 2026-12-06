package checker

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DCchoudhury15/isowatch/history"
)

func ms(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }

// recount is Gitea's comment path: insert a comment, then
// UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE
// issue_id = 1). The count lists comment c0 plus, when own is true, the
// comment it inserted itself. issueOld is the issue version it replaced.
func recount(id string, xid, issueOld uint32, snap string, own bool, start, commit time.Time) *history.Txn {
	t := &history.Txn{
		ID: id, Xids: []uint32{xid}, Isolation: "read committed", Start: start, Commit: commit,
		Statements: []string{"INSERT INTO comment (issue_id) VALUES ($1)", "UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = $1) WHERE id = $2"},
		Reads:      []history.Read{{Table: "comment", Key: "c0", Xmin: 10, Stmt: 1, Q: 1, P: 1}},
		Writes: []history.Write{
			{Table: "comment", NewKey: "c" + id, NewXmin: xid, Stmt: 0, Q: 0},
			{Table: "issue", OldKey: "1", OldXmin: issueOld, NewKey: "1", NewXmin: xid, Stmt: 1, Q: 1},
		},
		Preds: []history.PredRead{{Stmt: 1, Q: 1, Table: "comment", Pred: "comments of issue 1", Snap: snap}},
	}
	if own {
		t.Preds[0].Own = []history.Version{{Table: "comment", Key: "c" + id, Xmin: xid}}
	}
	return t
}

// The race we found in Gitea. T1 and T2 each add a comment and count the
// comments again. Each count ran while the other was still running, so
// each missed the other's comment. T2 waited for T1's lock on the issue
// row and then replaced T1's version with its smaller count.
func giteaPair() (*history.Txn, *history.Txn) {
	t1 := recount("T1", 100, 50, "90:102:101", true, ms(0), ms(30))
	t2 := recount("T2", 101, 100, "90:102:100", true, ms(5), ms(40))
	return t1, t2
}

func TestStaleCountIsFound(t *testing.T) {
	for _, order := range []string{"T1 first", "T2 first"} {
		t.Run(order, func(t *testing.T) {
			c := New(Options{})
			t1, t2 := giteaPair()
			first, second := t1, t2
			if order == "T2 first" {
				first, second = t2, t1
			}
			if got := c.Add(first); len(got) != 0 {
				t.Fatalf("one transaction alone: %+v", got)
			}
			a := mustOne(t, c.Add(second), GSingle)
			if !a.Phantom || a.Unexpected {
				t.Fatalf("phantom %v unexpected %v", a.Phantom, a.Unexpected)
			}
			if !strings.HasPrefix(a.Summary, "Stale value written to issue(1): txn T2 read rows of comment chosen by a condition") ||
				!strings.Contains(a.Summary, "could not see comment(cT1), which txn T1 was writing") {
				t.Fatalf("summary: %s", a.Summary)
			}
			var missed *Step
			for i := range a.Steps {
				if a.Steps[i].Action == "missed" {
					missed = &a.Steps[i]
				}
			}
			if missed == nil || missed.Txn != "T2" || !strings.Contains(missed.SQL, "SELECT count(*)") || missed.Key != "cT1" {
				t.Fatalf("steps: %+v", a.Steps)
			}
			if !strings.Contains(a.Fix, "Lock issue(1) before the read") || !strings.Contains(a.Fix, "SET n = n + 1") {
				t.Fatalf("fix: %s", a.Fix)
			}
		})
	}
}

// At REPEATABLE READ PostgreSQL rejects T2's update of a row T1 changed,
// so the same cycle there points to missing data or a bug.
func TestStaleCountUnexpectedAtRepeatableRead(t *testing.T) {
	c := New(Options{})
	t1, t2 := giteaPair()
	t1.Isolation, t2.Isolation = "repeatable read", "repeatable read"
	c.Add(t1)
	if a := mustOne(t, c.Add(t2), GSingle); !a.Unexpected {
		t.Fatal("G-single should be impossible at repeatable read")
	}
}

// When T2's count ran after T1 committed, its snapshot shows T1 as done
// and the count lists T1's comment: no race, no edge.
func TestCountAfterCommitIsClean(t *testing.T) {
	c := New(Options{})
	t1 := recount("T1", 100, 50, "90:101:", true, ms(0), ms(30))
	t2 := recount("T2", 101, 100, "90:102:", true, ms(35), ms(40))
	t2.Reads = append(t2.Reads, history.Read{Table: "comment", Key: "cT1", Xmin: 100, Stmt: 1, Q: 1, P: 1})
	c.Add(t1)
	if got := c.Add(t2); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
	if e := c.Stats().Edges; e != 2 { // T1 -ww-> T2 and T1 -wr-> T2
		t.Fatalf("edges = %d, want 2", e)
	}
}

// Neither count lists its own comment, so nothing shows which rows match
// the condition until a later count T3 lists both. The cycle between T1
// and T2 is then found, whatever order the three arrive in.
func TestEvidenceFromAThirdReader(t *testing.T) {
	t1 := recount("T1", 100, 50, "90:102:101", false, ms(0), ms(30))
	t2 := recount("T2", 101, 100, "90:102:100", false, ms(5), ms(40))
	t3 := &history.Txn{
		ID: "T3", Isolation: "read committed", Start: ms(50), Commit: ms(60),
		Statements: []string{"SELECT count(*) FROM comment WHERE issue_id = $1"},
		Reads: []history.Read{
			{Table: "comment", Key: "c0", Xmin: 10, P: 1},
			{Table: "comment", Key: "cT1", Xmin: 100, P: 1},
			{Table: "comment", Key: "cT2", Xmin: 101, P: 1},
		},
		Preds: []history.PredRead{{Table: "comment", Pred: "comments of issue 1", Snap: "102:102:"}},
	}
	for _, perm := range permutations([]*history.Txn{t1, t2, t3}) {
		c := New(Options{})
		var all []Anomaly
		var ids []string
		for _, x := range perm {
			ids = append(ids, x.ID)
			all = append(all, c.Add(x)...)
		}
		if len(all) != 1 || all[0].Kind != GSingle || !all[0].Phantom {
			t.Fatalf("order %v: got %d anomalies %+v", ids, len(all), all)
		}
	}
	// Without T3 nothing is known.
	c := New(Options{})
	c.Add(t1)
	if got := c.Add(t2); len(got) != 0 {
		t.Fatalf("no evidence, but got %+v", got)
	}
}

// A writer that started after the reader committed can only come after
// it: no edge, even though the reader's snapshot did not include it.
func TestNoEdgeWithoutOverlap(t *testing.T) {
	c := New(Options{})
	r := recount("R", 100, 50, "90:101:", true, ms(0), ms(10))
	w := recount("W", 105, 100, "90:106:", true, ms(20), ms(30))
	w.Reads = append(w.Reads, history.Read{Table: "comment", Key: "cR", Xmin: 100, Stmt: 1, Q: 1, P: 1})
	c.Add(r)
	c.Add(w)
	if e := c.Stats().Edges; e != 2 { // R -ww-> W, R -wr-> W
		t.Fatalf("edges = %d, want 2", e)
	}
}

// Conditions are named per source: the same condition id on two clusters
// is two conditions.
func TestConditionsArePerSource(t *testing.T) {
	c := New(Options{})
	t1, t2 := giteaPair()
	t1.Source, t2.Source = "a", "b"
	t2.Writes[1].OldXmin = 50 // its own issue row on cluster b
	c.Add(t1)
	if got := c.Add(t2); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// Everything about conditions leaves with the transactions.
func TestEvictForgetsConditions(t *testing.T) {
	c := New(Options{Window: time.Second})
	t1, t2 := giteaPair()
	c.Add(t1)
	c.Add(t2)
	if len(c.predIDs) != 1 {
		t.Fatalf("conditions = %d", len(c.predIDs))
	}
	c.Evict(ms(5000))
	if len(c.predIDs) != 0 || len(c.vers) != 0 || len(c.rowIDs) != 0 || len(c.nodeIDs) != 0 || len(c.tpreds) != 0 || len(c.vpreds) != 0 {
		t.Fatalf("left: %d conditions, %d versions, %d rows, %d nodes, %d transactions with conditions, %d versions with conditions",
			len(c.predIDs), len(c.vers), len(c.rowIDs), len(c.nodeIDs), len(c.tpreds), len(c.vpreds))
	}
	if free := len(c.preds.free); free != int(c.preds.n)-1 {
		t.Fatalf("condition records: %d free of %d", free, c.preds.n-1)
	}
	// The same ids again start from nothing and find the race again.
	t1, t2 = giteaPair()
	c.Add(t1)
	mustOne(t, c.Add(t2), GSingle)
}

// The writer of a version a count listed leaves the window first: the
// version stays known to match, but gives no edges any more.
func TestWriterLeavesBeforeReader(t *testing.T) {
	c := New(Options{Window: time.Second})
	t1 := recount("T1", 100, 50, "90:101:", true, ms(0), ms(10))
	c.Add(t1)
	c.Evict(ms(1500))
	t2 := recount("T2", 101, 100, "90:102:100", true, ms(5), ms(1600))
	if got := c.Add(t2); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
	c.Evict(ms(10000))
	if len(c.predIDs) != 0 || len(c.vers) != 0 || len(c.rowIDs) != 0 || len(c.tpreds) != 0 || len(c.vpreds) != 0 {
		t.Fatalf("left: %d conditions, %d versions, %d rows", len(c.predIDs), len(c.vers), len(c.rowIDs))
	}
}

func TestSnapshotParse(t *testing.T) {
	cases := []struct {
		snap   string
		xids   []uint32
		missed bool
	}{
		{"90:102:100", []uint32{100}, true},  // running
		{"90:102:100", []uint32{101}, false}, // committed before
		{"90:102:100", []uint32{102}, true},  // started after
		{"90:102:", []uint32{95, 300}, true},
		{"90:102:", nil, false},
		// xmax crossed 2^32: xid 4294967295 is running, xid 2 started
		// before xmax (4294967300 is 4 after wraparound), 5 after it.
		{"4294967290:4294967300:4294967295", []uint32{4294967295}, true},
		{"4294967290:4294967300:4294967295", []uint32{2}, false},
		{"4294967290:4294967300:4294967295", []uint32{5}, true},
		{"4294967290:4294967300:4294967295", []uint32{4294967291}, false},
		{"bad", []uint32{1}, false},
		{"1:2:x", []uint32{5}, false},
		{"", []uint32{5}, false},
	}
	for _, c := range cases {
		s := parseSnapshot(c.snap)
		if got := s.missed(c.xids); got != c.missed {
			t.Errorf("%q %v: missed %v, want %v", c.snap, c.xids, got, c.missed)
		}
	}
}

// Many concurrent recounts of one issue, arriving in every order: the
// stale counts are found in every order. As with row edges, a longer cycle
// through the same transactions is reported only in some orders, because
// each Add reports the shortest cycle through each neighbor of the new
// transaction.
func TestRecountsArrivalOrder(t *testing.T) {
	// T1..T3 overlap; each count ran while the one before it was still
	// running, then waited for its lock and replaced its issue version.
	// T4 came last, saw everything and lists every comment.
	txns := []*history.Txn{
		recount("T1", 100, 50, "90:101:", true, ms(0), ms(10)),
		recount("T2", 101, 100, "90:102:100", true, ms(5), ms(20)),
		recount("T3", 102, 101, "90:103:101", true, ms(8), ms(30)),
		recount("T4", 103, 102, "90:104:", false, ms(12), ms(40)),
	}
	txns[3].Reads = append(txns[3].Reads,
		history.Read{Table: "comment", Key: "cT1", Xmin: 100, Stmt: 1, Q: 1, P: 1},
		history.Read{Table: "comment", Key: "cT2", Xmin: 101, Stmt: 1, Q: 1, P: 1},
		history.Read{Table: "comment", Key: "cT3", Xmin: 102, Stmt: 1, Q: 1, P: 1})
	var want string
	for _, perm := range permutations(txns) {
		c := New(Options{})
		var all []Anomaly
		for _, x := range perm {
			all = append(all, c.Add(x)...)
		}
		var sig []string
		for _, a := range all {
			if len(a.Edges) == 2 {
				sig = append(sig, fmt.Sprintf("%s/%d/%v", a.Kind, len(a.Edges), a.Phantom))
			} else if a.Kind != G2 || !a.Phantom {
				t.Fatalf("unexpected %s: %s", a.Kind, a.Summary)
			}
		}
		got := fmt.Sprint(sortStrings(sig))
		if want == "" {
			want = got
			if got != "[G-single/2/true G-single/2/true]" {
				t.Fatalf("want the stale counts of T2 and T3, got %s", got)
			}
		}
		if got != want {
			t.Fatalf("order changed the result: %s vs %s", got, want)
		}
	}
}

func sortStrings(xs []string) []string {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
	return xs
}

// An rw-pred edge shares the version slot of an rw edge between the same
// two transactions, so an edge set stays small. The rw edge wins the slot;
// either kind can come first.
func TestEdgeSetSharesTheRWSlot(t *testing.T) {
	for _, prwFirst := range []bool{true, false} {
		var s edgeSet
		if prwFirst {
			s = edgeSet{}
			s.has[kPRW], s.vk[kRW] = true, 7
			s.has[kRW], s.vk[kRW] = true, 9
		} else {
			s.has[kRW], s.vk[kRW] = true, 9
			s.has[kPRW] = true
		}
		if e := s.best(1, 2); e.kind != kRW || e.vk != 9 {
			t.Fatalf("best = %+v", e)
		}
		// The rw edge's version leaves: the rw-pred edge no longer knows
		// its own version, so it goes too.
		s.keepOnly(map[vid]bool{7: true})
		if !s.empty() {
			t.Fatalf("left %+v", s)
		}
	}
	var s edgeSet
	s.has[kPRW], s.vk[kRW] = true, 7
	s.keepOnly(map[vid]bool{7: true})
	if e := s.best(1, 2); e.kind != kPRW || e.vk != 7 {
		t.Fatalf("alone, rw-pred keeps its version: %+v", e)
	}
	s.keepOnly(map[vid]bool{})
	if !s.empty() {
		t.Fatal("its version left, so it goes")
	}
}

// addEdge keeps the rw version when an rw-pred edge comes later.
func TestAddEdgeKeepsRWVersion(t *testing.T) {
	c := New(Options{})
	a, b := c.newNode("a"), c.newNode("b")
	if !c.addEdge(a, b, kRW, 9) || !c.addEdge(a, b, kPRW, 7) || c.addEdge(a, b, kPRW, 8) {
		t.Fatal("each kind is added once")
	}
	if e := c.nodeAt(a).out.ptr(b).best(a, b); e.kind != kRW || e.vk != 9 {
		t.Fatalf("best = %+v", e)
	}
	c2 := New(Options{})
	a, b = c2.newNode("a"), c2.newNode("b")
	c2.addEdge(a, b, kPRW, 7)
	c2.addEdge(a, b, kRW, 9)
	if e := c2.nodeAt(a).out.ptr(b).best(a, b); e.kind != kRW || e.vk != 9 {
		t.Fatalf("best = %+v", e)
	}
}

// closePair is Gitea's close path with a join count: A closes issue 1 and
// B issue 2, then each runs UPDATE label SET num_closed_issues = (SELECT
// count(*) ... JOIN issue ...), which reads both issues. B could not see
// A's close and replaced A's count. With oneStatement false, the reads
// were made by an earlier statement instead.
func closePair(oneStatement bool) (*history.Txn, *history.Txn) {
	q := 1
	if !oneStatement {
		q = 2
	}
	stmts := []string{"UPDATE issue SET is_closed = true WHERE id = $1", "UPDATE label SET num_closed_issues = (SELECT count(*) FROM issue_label JOIN issue ON ...) WHERE id = $1", "SELECT * FROM issue"}
	a := &history.Txn{ID: "A", Xids: []uint32{100}, Isolation: "read committed", Start: ms(0), Commit: ms(10), Statements: stmts,
		Reads:  []history.Read{{Table: "issue", Key: "2", Xmin: 1, Stmt: q, Q: q}},
		Writes: []history.Write{{Table: "issue", OldKey: "1", OldXmin: 1, NewKey: "1", NewXmin: 100, Stmt: 0, Q: 0}, {Table: "label", OldKey: "1", OldXmin: 1, NewKey: "1", NewXmin: 100, Stmt: 1, Q: 1}}}
	b := &history.Txn{ID: "B", Xids: []uint32{101}, Isolation: "read committed", Start: ms(1), Commit: ms(20), Statements: stmts,
		Reads:  []history.Read{{Table: "issue", Key: "1", Xmin: 1, Stmt: q, Q: q}},
		Writes: []history.Write{{Table: "issue", OldKey: "2", OldXmin: 1, NewKey: "2", NewXmin: 101, Stmt: 0, Q: 0}, {Table: "label", OldKey: "1", OldXmin: 100, NewKey: "1", NewXmin: 101, Stmt: 1, Q: 1}}}
	return a, b
}

// A count read and written by one statement, that missed a change to a
// row it read, wrote a stale value: say so, and suggest locking the row it
// writes, since the read cannot take a lock of its own. When the read was
// an earlier statement, that is not known, and the usual text stays.
func TestStaleValueFromOneStatement(t *testing.T) {
	a, b := closePair(true)
	c := New(Options{})
	got := mustOne(t, append(c.Add(a), c.Add(b)...), GSingle)
	if want := "Stale value written to label(1): txn B read issue(1) before txn A changed it, and in the same statement replaced txn A's version of label(1)"; !strings.HasPrefix(got.Summary, want) {
		t.Fatalf("summary: %s", got.Summary)
	}
	if !strings.Contains(got.Fix, "Lock label(1) at the start of the transaction") || strings.Contains(got.Fix, "add FOR UPDATE to") {
		t.Fatalf("fix: %s", got.Fix)
	}

	a, b = closePair(false)
	c = New(Options{})
	got = mustOne(t, append(c.Add(a), c.Add(b)...), GSingle)
	if strings.HasPrefix(got.Summary, "Stale value") || !strings.Contains(got.Fix, `add FOR UPDATE to "SELECT * FROM issue"`) {
		t.Fatalf("reads in another statement: %s\n%s", got.Summary, got.Fix)
	}
}

// closeTxn closes issue `closes` and recounts label `label` in one
// statement that read the given issue versions (key -> xmin).
func closeTxn(id string, xid uint32, closes string, label string, labelOld uint32, read map[string]uint32, start, commit int) *history.Txn {
	t := &history.Txn{ID: id, Xids: []uint32{xid}, Isolation: "read committed", Start: ms(start), Commit: ms(commit),
		Statements: []string{"UPDATE issue SET is_closed = true WHERE id = $1", "UPDATE label SET num_closed_issues = (SELECT count(*) FROM issue_label JOIN issue ON ...) WHERE id = $1"},
		Writes: []history.Write{{Table: "issue", OldKey: closes, OldXmin: 1, NewKey: closes, NewXmin: xid, Stmt: 0, Q: 0},
			{Table: "label", OldKey: label, OldXmin: labelOld, NewKey: label, NewXmin: xid, Stmt: 1, Q: 1}}}
	keys := make([]string, 0, len(read))
	for k := range read {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		t.Reads = append(t.Reads, history.Read{Table: "issue", Key: k, Xmin: read[k], Stmt: 1, Q: 1})
	}
	return t
}

// Two recounts of label 1 that each missed the other's close, with a
// third one writing the label between them: a write skew. Both write the
// label, so locking it first is the fix, and the read inside the UPDATE
// is not told to add FOR UPDATE.
func TestWriteSkewFixLocksTheSharedRow(t *testing.T) {
	a := closeTxn("A", 100, "1", "1", 1, map[string]uint32{"2": 1, "3": 1}, 0, 10)
	cc := closeTxn("C", 102, "3", "1", 100, map[string]uint32{"1": 100, "2": 1}, 1, 20)
	b := closeTxn("B", 101, "2", "1", 102, map[string]uint32{"1": 1, "3": 102}, 2, 30)
	c := New(Options{})
	var skew []Anomaly
	for _, x := range []*history.Txn{a, cc, b} {
		for _, an := range c.Add(x) {
			if an.Kind == WriteSkew {
				skew = append(skew, an)
			}
		}
	}
	if len(skew) != 1 {
		t.Fatalf("want 1 write skew, got %+v", skew)
	}
	if f := skew[0].Fix; !strings.Contains(f, "Lock label(1) at the start of the transaction") || strings.Contains(f, "add FOR UPDATE to") {
		t.Fatalf("fix: %s", f)
	}
}

// Recounts of two different labels share no row, so no row is named.
func TestWriteSkewFixWithoutASharedRow(t *testing.T) {
	a := closeTxn("A", 100, "1", "1", 1, map[string]uint32{"2": 1}, 0, 10)
	b := closeTxn("B", 101, "2", "2", 1, map[string]uint32{"1": 1}, 1, 20)
	c := New(Options{})
	got := mustOne(t, append(c.Add(a), c.Add(b)...), WriteSkew)
	if f := got.Fix; !strings.Contains(f, "Lock one row that every one of these transactions changes") || strings.Contains(f, "add FOR UPDATE to") || strings.Contains(f, "label(") {
		t.Fatalf("fix: %s", f)
	}
}
