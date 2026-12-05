package checker

import (
	"fmt"
	"testing"
	"time"

	"github.com/DCchoudhury15/isowatch/history"
)

// BenchmarkAddContended: every transaction reads and writes the same hot row
// (worst case: long version chains and many edges).
func BenchmarkAddContended(b *testing.B) {
	c := New(Options{Window: time.Hour})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		x := uint32(i + 2)
		c.Add(&history.Txn{
			ID: fmt.Sprint(i), Xids: []uint32{x}, Commit: t0,
			Reads:  []history.Read{{Table: "acct", Key: "1", Xmin: x - 1, Stmt: 0}},
			Writes: []history.Write{{Table: "acct", OldKey: "1", OldXmin: x - 1, NewKey: "1", NewXmin: x, Stmt: 1}},
		})
	}
}

// BenchmarkAddSpread: transactions touch 10,000 different rows (typical case).
func BenchmarkAddSpread(b *testing.B) {
	c := New(Options{Window: time.Hour})
	last := map[string]uint32{}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		x := uint32(i + 1_000_000)
		key := fmt.Sprint(i % 10000)
		prev, ok := last[key]
		if !ok {
			prev = 1
		}
		last[key] = x
		c.Add(&history.Txn{
			ID: fmt.Sprint(i), Xids: []uint32{x}, Commit: t0,
			Reads:  []history.Read{{Table: "acct", Key: key, Xmin: prev, Stmt: 0}},
			Writes: []history.Write{{Table: "acct", OldKey: key, OldXmin: prev, NewKey: key, NewXmin: x, Stmt: 1}},
		})
	}
}

// BenchmarkHotRowReads: every transaction reads one hot row (a config row)
// and updates a row of its own. The hot row changes every 20,000
// transactions, so each of its versions has up to 20,000 readers.
func BenchmarkHotRowReads(b *testing.B) {
	c := New(Options{Window: time.Hour})
	cfg := uint32(1)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		x := uint32(i + 1_000_000)
		t := &history.Txn{
			ID: fmt.Sprint(i), Xids: []uint32{x}, Commit: t0,
			Reads:  []history.Read{{Table: "cfg", Key: "1", Xmin: cfg, Stmt: 0}},
			Writes: []history.Write{{Table: "acct", OldKey: fmt.Sprint(i), OldXmin: 1, NewKey: fmt.Sprint(i), NewXmin: x, Stmt: 1}},
		}
		if i%20000 == 19999 {
			t.Writes = append(t.Writes, history.Write{Table: "cfg", OldKey: "1", OldXmin: cfg, NewKey: "1", NewXmin: x, Stmt: 2})
			cfg = x
		}
		c.Add(t)
	}
}

// spreadTxn is transaction i of a workload over 10,000 rows, where every
// 50th transaction is a lost update.
func spreadTxn(i int, last map[string]uint32, at time.Time) *history.Txn {
	x := uint32(i + 1_000_000)
	key := fmt.Sprint(i % 10000)
	prev, ok := last[key]
	if !ok {
		prev = 1
	}
	read := prev
	if i%50 == 0 && ok {
		read = prev - 1 // a stale read: the write below skips a version
	}
	last[key] = x
	return &history.Txn{
		ID: fmt.Sprint(i), Xids: []uint32{x}, Start: at, Commit: at,
		Reads:  []history.Read{{Table: "acct", Key: key, Xmin: read, Stmt: 0}},
		Writes: []history.Write{{Table: "acct", OldKey: key, OldXmin: prev, NewKey: key, NewXmin: x, Stmt: 1}},
	}
}

// BenchmarkTickWithBigWindow: 200,000 transactions in the window. Each
// iteration adds 100 more, then does what the collector does on its timer:
// count lost writes and evict.
func BenchmarkTickWithBigWindow(b *testing.B) {
	c := New(Options{Window: time.Hour})
	last := map[string]uint32{}
	i := 0
	for ; i < 200_000; i++ {
		c.Add(spreadTxn(i, last, t0.Add(time.Duration(i)*time.Millisecond)))
	}
	c.LostWrites()
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for j := 0; j < 100; j++ {
			c.Add(spreadTxn(i, last, t0.Add(time.Duration(i)*time.Millisecond)))
			i++
		}
		c.LostWrites()
		c.Evict(t0.Add(time.Duration(i)*time.Millisecond + time.Hour - 200*time.Second))
	}
}

// BenchmarkLateWideReader: a report that read 5,000 rows commits after
// all of them were replaced, and 30 other transactions read each new
// version. Only the report's Add is timed.
func BenchmarkLateWideReader(b *testing.B) {
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		c := New(Options{Window: time.Hour})
		var reads, newer []history.Read
		for i := 0; i < 5000; i++ {
			k := fmt.Sprint(i)
			x := uint32(10000 + i)
			c.Add(&history.Txn{ID: "W" + k, Xids: []uint32{x}, Commit: t0,
				Writes: []history.Write{{Table: "k", OldKey: k, OldXmin: 5, NewKey: k, NewXmin: x, Stmt: 0}}})
			reads = append(reads, history.Read{Table: "k", Key: k, Xmin: 5})
			newer = append(newer, history.Read{Table: "k", Key: k, Xmin: x})
		}
		for j := 0; j < 30; j++ {
			c.Add(&history.Txn{ID: fmt.Sprint("F", j), Commit: t0, Reads: newer})
		}
		b.StartTimer()
		c.Add(&history.Txn{ID: "report", Xids: []uint32{999}, Commit: t0, Reads: reads,
			Writes: []history.Write{{Table: "z", OldKey: "1", OldXmin: 3, NewKey: "1", NewXmin: 999, Stmt: 1}}})
	}
}
