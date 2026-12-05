package checker

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/DCchoudhury15/isowatch/history"
)

// Two clusters can hold the same table, key and xmin, for example staging
// restored from a copy of production. Their versions must never match.
func TestSourcesNeverMix(t *testing.T) {
	t1, t2 := lostUpdatePair()
	t1.Source, t2.Source = "cluster-a", "cluster-b"
	c := New(Options{})
	c.Add(t1)
	if got := c.Add(t2); len(got) != 0 {
		t.Fatalf("transactions on different clusters must not form a cycle, got %+v", got)
	}
	if s := c.Stats(); s.Edges != 0 {
		t.Fatalf("want no edges between clusters, got %d", s.Edges)
	}

	// The same pair on one cluster is still a lost update.
	t1, t2 = lostUpdatePair()
	t1.Source, t2.Source = "cluster-a", "cluster-a"
	c = New(Options{})
	c.Add(t1)
	mustOne(t, c.Add(t2), LostUpdate)
	if lost := c.LostWrites(); lost != 1 {
		t.Fatalf("want 1 lost write on one cluster, got %d", lost)
	}
}

// A request that used two clusters: xid 500 on cluster a is not the writer
// of a version with xmin 500 on cluster b, so that read is a real read.
func TestOwnWritesAreOnTheSameSourceOnly(t *testing.T) {
	c := New(Options{GroupBy: ByTrace})
	w := txn("W", []uint32{500}, nil, []history.Write{upd("acct", "y", 400, 500, 0)})
	w.Source, w.TraceID = "b", "other"
	a := txn("A", []uint32{500}, nil, []history.Write{upd("jobs", "x", 499, 500, 0)})
	a.Source, a.TraceID = "a", "req"
	r := txn("B", nil, []history.Read{rd("acct", "y", 500, 0)}, nil)
	r.Source, r.TraceID = "b", "req"
	for _, x := range []*history.Txn{w, a, r} {
		c.Add(x)
	}
	if s := c.Stats(); s.Edges != 1 {
		t.Fatalf("want 1 edge (W wrote what B read), got %d", s.Edges)
	}
	ni := c.nodeIDs["trace:req"]
	srcB, srcA := c.names.id("b"), c.names.id("a")
	if c.owns(ni, srcB, 500) || !c.owns(ni, srcA, 500) {
		t.Fatalf("owns must look at the source: owns(b,500)=%v owns(a,500)=%v", c.owns(ni, srcB, 500), c.owns(ni, srcA, 500))
	}
}

// wideReader builds the case where one late transaction R read the rows
// that writers W0000, W0001, ... had already replaced, so R has an edge to
// each writer, and R also replaced a hot row z that 50 other transactions
// read. followers transactions each read every writer's new version, so a
// search from any writer has many nodes to visit. change may add to a
// writer before it is added; before may add transactions just before R.
func wideReader(writers, followers int, change func(i int, w *history.Txn), before func(c *Checker)) (*Checker, []Anomaly) {
	c := New(Options{MaxVisit: 10})
	for i := 0; i < 50; i++ {
		c.Add(txn(fmt.Sprintf("Z%02d", i), nil, []history.Read{rd("z", "1", 100, 0)}, nil))
	}
	var reads, newer []history.Read
	for i := 0; i < writers; i++ {
		k := fmt.Sprint(i)
		x := uint32(10000 + i)
		w := txn(fmt.Sprintf("W%04d", i), []uint32{x}, nil, []history.Write{upd("k", k, uint32(5000+i), x, 1)})
		if change != nil {
			change(i, w)
		}
		c.Add(w)
		reads = append(reads, rd("k", k, uint32(5000+i), 0))
		newer = append(newer, rd("k", k, x, 0))
	}
	for j := 0; j < followers; j++ {
		c.Add(txn(fmt.Sprintf("F%02d", j), nil, newer, nil))
	}
	if before != nil {
		before(c)
	}
	return c, c.Add(txn("R", []uint32{999}, reads, []history.Write{upd("z", "1", 100, 999, 1)}))
}

// A cycle of two is found even when the searches before it used up the
// budget: here the 16 searches from W0000 to W0015 each visit MaxVisit
// followers, and W0019 has the cycle.
func TestDirectCyclesNeedNoBudget(t *testing.T) {
	_, got := wideReader(20, 30, func(i int, w *history.Txn) {
		if i == 19 { // W0019 -rw-> R (it read z@100) and R -rw-> W0019
			w.Reads = append(w.Reads, rd("z", "1", 100, 0))
		}
	}, nil)
	a := mustOne(t, got, WriteSkew)
	ids := map[string]bool{}
	for _, e := range a.Edges {
		ids[e.From] = true
	}
	if !ids["R"] || !ids["W0019"] || len(ids) != 2 {
		t.Fatalf("want the cycle R <-> W0019, got %+v", a.Edges)
	}
}

// A late transaction linked to 2,000 others gets one budget of searching,
// not one full search per link.
func TestSearchBudgetBoundsWorkPerTransaction(t *testing.T) {
	var before int64
	c, got := wideReader(2000, 30, nil, func(c *Checker) { before = c.visits })
	if len(got) != 0 {
		t.Fatalf("no cycle expected, got %+v", got)
	}
	limit := int64(perTargetMax*c.opts.MaxVisit + 1)
	if used := c.visits - before; used > limit {
		t.Fatalf("one Add visited %d nodes, want at most %d", used, limit)
	}
}

// A longer cycle behind a hot row is still found: the hot row gives R more
// incoming edges than MaxVisit, but the search goes forward from W0003.
func TestLongerCycleBehindHotRow(t *testing.T) {
	_, got := wideReader(20, 0, func(i int, w *history.Txn) {
		if i == 3 { // W0003 also inserts y
			w.Writes = append(w.Writes, history.Write{Table: "y", NewKey: "1", NewXmin: 10003, Stmt: 2})
		}
	}, func(c *Checker) {
		// X read W0003's y and the z that R replaces.
		c.Add(txn("X", nil, []history.Read{rd("y", "1", 10003, 0), rd("z", "1", 100, 1)}, nil))
	})
	a := mustOne(t, got, G2Item)
	var path []string
	for _, e := range a.Edges {
		path = append(path, e.From+"-"+string(e.Kind)+"->"+e.To)
	}
	if fmt.Sprint(path) != "[R-rw->W0003 W0003-wr->X X-rw->R]" {
		t.Fatalf("want R -rw-> W0003 -wr-> X -rw-> R, got %v", path)
	}
}

// One request that used two clusters: a read on cluster a is never the
// base of a write on cluster b, even with the same table and key.
func TestByTraceBaseReadIsOnTheSameSource(t *testing.T) {
	c := New(Options{GroupBy: ByTrace})
	r := txn("readA", nil, []history.Read{rd("t", "2", 102, 0)}, nil)
	r.Source, r.TraceID, r.Start, r.Commit = "a", "req", at(1), at(2)
	w := txn("writeB", []uint32{108}, nil, []history.Write{upd("t", "2", 107, 108, 0)})
	w.Source, w.TraceID, w.Start, w.Commit = "b", "req", at(3), at(4)
	c.Add(r)
	c.Add(w)
	if got := c.basedOn(wref{slotOf(c, w), 0}); got.txn != 0 {
		t.Fatalf("a read on cluster a must not be the base of a write on cluster b, got %+v", c.txnAt(got.txn).t)
	}
}

// A worker that keeps one trace open for 10 minutes keeps only the last
// Window of its transactions, and races in that window are still found.
func TestByTraceLongRequestKeepsOnlyTheWindow(t *testing.T) {
	c := New(Options{GroupBy: ByTrace, Window: time.Minute})
	for i := 0; i < 600; i++ {
		k := fmt.Sprint(i)
		x := txn(fmt.Sprintf("job-%d", i), []uint32{uint32(1000 + i)},
			[]history.Read{rd("jobs", k, 1, 0)}, []history.Write{upd("jobs", k, 1, uint32(1000+i), 1)})
		x.TraceID, x.Start, x.Commit = "worker", at(i), at(i)
		c.Add(x)
		if i%5 == 0 {
			c.Evict(at(i))
		}
	}
	n := c.node("trace:worker")
	if n == nil {
		t.Fatal("the running request must keep its node")
	}
	if len(n.txns) > 70 {
		t.Fatalf("want about one minute of transactions in the node, got %d", len(n.txns))
	}
	writers := 0
	for _, vi := range c.vers {
		if c.verAt(vi).writer.txn != 0 {
			writers++
		}
	}
	if writers > 70 || len(n.vers) > 3*70 {
		t.Fatalf("old versions must be forgotten: %d writers, %d versions", writers, len(n.vers))
	}

	// A race with the newest job is found.
	o := txn("O", []uint32{2000}, []history.Read{rd("jobs", "599", 1, 0)}, []history.Write{upd("jobs", "599", 1599, 2000, 1)})
	o.TraceID, o.Start, o.Commit = "other", at(599), at(600)
	mustOne(t, c.Add(o), LostUpdate)

	// The same shape with a job that left the window is not.
	o2 := txn("O2", []uint32{2001}, []history.Read{rd("jobs", "0", 1, 0)}, []history.Write{upd("jobs", "0", 1000, 2001, 1)})
	o2.TraceID, o2.Start, o2.Commit = "other2", at(599), at(600)
	if got := c.Add(o2); len(got) != 0 {
		t.Fatalf("job-0 left the window, got %+v", got)
	}
}

func TestEvictHandlesCommitsOutOfOrder(t *testing.T) {
	c := New(Options{Window: time.Minute})
	late := txn("late", nil, []history.Read{rd("a", "1", 1, 0)}, nil)
	late.Commit = at(100)
	early := txn("early", nil, []history.Read{rd("a", "2", 1, 0)}, nil)
	early.Commit = at(10)
	c.Add(late)
	c.Add(early)
	if n := c.Evict(at(10).Add(time.Minute + time.Second)); n != 1 {
		t.Fatalf("want 1 evicted, got %d", n)
	}
	if c.node("early") != nil || c.node("late") == nil {
		t.Fatal("only the early transaction should be gone")
	}
	if n := c.Evict(at(100).Add(time.Minute + time.Second)); n != 1 || len(c.nodeIDs) != 0 {
		t.Fatalf("want the late one gone too, evicted %d, live %d", n, len(c.nodeIDs))
	}
	if len(c.vers) != 0 || len(c.rowIDs) != 0 {
		t.Fatalf("indexes must be empty: %d versions, %d rows", len(c.vers), len(c.rowIDs))
	}
}

func TestReportedCyclesAreForgotten(t *testing.T) {
	c := New(Options{Window: time.Minute})
	t1, t2 := lostUpdatePair()
	c.Add(t1)
	mustOne(t, c.Add(t2), LostUpdate)
	if len(c.reported) != 1 {
		t.Fatalf("want 1 reported cycle, got %d", len(c.reported))
	}
	c.Evict(at(1).Add(2 * time.Minute))
	if len(c.reported) != 0 || len(c.reportedAt) != 0 {
		t.Fatalf("reported cycles must leave with the window: %d, %d", len(c.reported), len(c.reportedAt))
	}
}

func TestLostWritesOnlyRecountsChangedRows(t *testing.T) {
	c := New(Options{Window: time.Hour})
	for i := 0; i < 1000; i++ {
		k := fmt.Sprint(i)
		c.Add(txn(fmt.Sprint("T", i), []uint32{uint32(5000 + i)}, []history.Read{rd("c", k, 1, 0)}, []history.Write{upd("c", k, 1, uint32(5000+i), 1)}))
	}
	c.LostWrites()
	before := c.lost.recounted
	// A lost update on row 5.
	c.Add(txn("late", []uint32{9000}, []history.Read{rd("c", "5", 1, 0)}, []history.Write{upd("c", "5", 5005, 9000, 1)}))
	if lost := c.LostWrites(); lost != 1 {
		t.Fatalf("want 1 lost write, got %d", lost)
	}
	if got := c.lost.recounted - before; got != 1 {
		t.Fatalf("only row 5 changed, but %d rows were counted again", got)
	}
}

// slotOf returns the position of a transaction in the checker, or 0.
func slotOf(c *Checker, t *history.Txn) int32 {
	for i := int32(1); i < c.txns.n; i++ {
		if c.txnAt(i).t == t {
			return i
		}
	}
	return 0
}

// lostWritesFullScan is the plain way to count lost writes: look at every
// write in the window. The incremental count must always equal it.
func lostWritesFullScan(c *Checker) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	skipped := map[vid]bool{}
	var starts []vid
	for ti := int32(1); ti < c.txns.n; ti++ {
		tr := c.txnAt(ti)
		if tr.t == nil {
			continue
		}
		for i, w := range tr.writes {
			ref := wref{ti, int32(i)}
			for _, k := range c.skippedRange(ref, nil) {
				skipped[k] = true
			}
			if k, ok := w.created(); ok {
				if !c.replaced(k) {
					starts = append(starts, k)
				}
			} else if w.oldXmin != 0 {
				if b := c.basedOn(ref); b.txn != 0 {
					starts = append(starts, c.readVersion(b))
				}
			}
		}
	}
	survived := map[vid]bool{}
	for _, cur := range starts {
		for steps := 0; steps < 100000; steps++ {
			if survived[cur] {
				break
			}
			survived[cur] = true
			ref, ok := c.writerOf(cur)
			if !ok {
				break
			}
			if c.txnAt(ref.txn).writes[ref.w].oldXmin == 0 {
				break
			}
			b := c.basedOn(ref)
			if b.txn == 0 {
				break
			}
			cur = c.readVersion(b)
		}
	}
	lost := 0
	for k := range skipped {
		if !survived[k] {
			lost++
		}
	}
	return lost
}

// randomHistory simulates apps on two clusters: stale reads, updates,
// inserts, deletes and primary key changes, from a few long requests.
type randomHistory struct {
	rng  *rand.Rand
	xid  map[string]uint32              // source -> next xid
	rows map[string]map[string][]uint32 // source -> key -> versions, newest last; nil slice = deleted
	n    int
}

func newRandomHistory(seed int64) *randomHistory {
	h := &randomHistory{
		rng:  rand.New(rand.NewSource(seed)),
		xid:  map[string]uint32{"a": 100, "b": 100},
		rows: map[string]map[string][]uint32{"a": {}, "b": {}},
	}
	for _, src := range []string{"a", "b"} {
		for k := 0; k < 4; k++ {
			h.rows[src][fmt.Sprint(k)] = []uint32{1}
		}
	}
	return h
}

func (h *randomHistory) liveKeys(src string) []string {
	var ks []string
	for k, vs := range h.rows[src] {
		if len(vs) > 0 {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	return ks
}

func (h *randomHistory) next(sec int) *history.Txn {
	src := []string{"a", "b"}[h.rng.Intn(2)]
	h.n++
	x := h.xid[src]
	h.xid[src]++
	t := &history.Txn{
		ID: fmt.Sprint("T", h.n), Source: src, Xids: []uint32{x},
		TraceID: fmt.Sprint("req", h.rng.Intn(4)),
		Start:   at(sec), Commit: at(sec).Add(time.Duration(h.rng.Intn(900)) * time.Millisecond),
	}
	keys := h.liveKeys(src)
	if len(keys) == 0 {
		return t
	}
	// Reads: the newest version, or an older one (a stale snapshot).
	for _, k := range keys {
		if h.rng.Intn(2) == 0 {
			continue
		}
		vs := h.rows[src][k]
		v := vs[len(vs)-1]
		if len(vs) > 1 && h.rng.Intn(3) == 0 {
			v = vs[h.rng.Intn(len(vs)-1)]
		}
		t.Reads = append(t.Reads, history.Read{Table: "t", Key: k, Xmin: v, Stmt: 0})
	}
	k := keys[h.rng.Intn(len(keys))]
	vs := h.rows[src][k]
	cur := vs[len(vs)-1]
	switch h.rng.Intn(10) {
	case 0: // delete
		t.Writes = append(t.Writes, history.Write{Table: "t", OldKey: k, OldXmin: cur, Stmt: 1})
		h.rows[src][k] = nil
	case 1: // primary key change
		nk := fmt.Sprint(len(h.rows[src]) + h.n)
		t.Writes = append(t.Writes, history.Write{Table: "t", OldKey: k, OldXmin: cur, NewKey: nk, NewXmin: x, Stmt: 1})
		h.rows[src][k] = nil
		h.rows[src][nk] = []uint32{x}
	case 2: // insert
		nk := fmt.Sprint("i", h.n)
		t.Writes = append(t.Writes, history.Write{Table: "t", NewKey: nk, NewXmin: x, Stmt: 1})
		h.rows[src][nk] = []uint32{x}
	default: // update
		t.Writes = append(t.Writes, history.Write{Table: "t", OldKey: k, OldXmin: cur, NewKey: k, NewXmin: x, Stmt: 1})
		h.rows[src][k] = append(vs, x)
	}
	return t
}

func TestLostWritesIncrementalMatchesFullScan(t *testing.T) {
	for _, group := range []GroupMode{ByTransaction, ByTrace} {
		for seed := int64(1); seed <= 40; seed++ {
			h := newRandomHistory(seed)
			c := New(Options{GroupBy: group, Window: 20 * time.Second})
			var pending []*history.Txn
			for sec := 0; sec < 150; sec++ {
				pending = append(pending, h.next(sec))
				// Arrive a little out of order.
				if len(pending) > 2 || h.rng.Intn(3) == 0 {
					i := h.rng.Intn(len(pending))
					c.Add(pending[i])
					pending = append(pending[:i], pending[i+1:]...)
				}
				if sec%7 == 0 {
					c.Evict(at(sec))
				}
				if got, want := c.LostWrites(), lostWritesFullScan(c); got != want {
					t.Fatalf("group %d seed %d second %d: incremental %d, full scan %d", group, seed, sec, got, want)
				}
			}
		}
	}
}

func TestListMapMatchesMap(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	var s listMap[int, int]
	ref := map[int]int{}
	for i := 0; i < 5000; i++ {
		k := rng.Intn(40)
		switch rng.Intn(3) {
		case 0, 1:
			s.put(k, i)
			ref[k] = i
		default:
			s.del(k)
			delete(ref, k)
		}
		if s.len() != len(ref) || len(s.vals) != len(ref) {
			t.Fatalf("step %d: len %d, want %d", i, s.len(), len(ref))
		}
		for rk, rv := range ref {
			if v, ok := s.get(rk); !ok || v != rv {
				t.Fatalf("step %d: get(%d) = %d %v, want %d", i, rk, v, ok, rv)
			}
		}
		for j, k := range s.keys {
			if ref[k] != s.vals[j] {
				t.Fatalf("step %d: entry %d=%d, want %d", i, k, s.vals[j], ref[k])
			}
			if s.pos != nil && s.pos[k] != int32(j) {
				t.Fatalf("step %d: index says %d is at %d, it is at %d", i, k, s.pos[k], j)
			}
		}
		if s.pos != nil && len(s.pos) != len(ref) {
			t.Fatalf("step %d: index has %d entries, want %d", i, len(s.pos), len(ref))
		}
	}
}

func TestTimeHeapGivesOldestFirst(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	var h timeHeap[int]
	var want []int
	for i := 0; i < 2000; i++ {
		s := rng.Intn(500)
		h.push(at(s), s)
		want = append(want, s)
	}
	sort.Ints(want)
	for i, w := range want {
		if got := h.pop().v; got != w {
			t.Fatalf("pop %d = %d, want %d", i, got, w)
		}
	}
	if _, ok := h.oldest(); ok {
		t.Fatal("heap should be empty")
	}
}
