package checker

import (
	"sort"
	"strconv"
	"strings"
)

// Reads by condition (phantoms)
//
// A count like SELECT count(*) FROM comment WHERE issue_id = 5 reads the
// rows its condition chose. A row another transaction was inserting at the
// same moment is not among them, and no row version records that the
// count missed it. So item edges alone never see this kind of race. The
// capture library records, for such a read (history.PredRead):
//
//   - which condition it was (the same SQL with the same parameter values
//     has the same id),
//   - which row versions it saw, and
//   - its snapshot: the xids still running when it started, and the first
//     xid that had not started yet (xmax).
//
// A version is known to match a condition once any read of the condition
// lists it; a version never changes, so it matches in every session. If a
// reader R of the condition could not see a version v that matches it,
// because v's writer W was still running at R's snapshot (W's xid is in
// the list, or at or above xmax), then R did not see W's write. That is an
// anti-dependency R -> W, like an rw edge on a row, and it is added as an
// edge of kind PRW. A reader whose own read shows the version, or whose
// snapshot cannot prove W was running, gets no edge.
//
// Edges are only added between transactions that overlapped in time (W
// started before R committed). A transaction that started after R ended
// can only follow R in any order, and on a busy condition every reader
// would otherwise get an edge to every later writer.

// predKey names a condition on one source.
type predKey struct {
	src uint32
	id  string
}

// predRec is one condition: the reads of it in the window, and the row
// versions known to match it.
type predRec struct {
	key     predKey
	readers stampList[pref]     // by the reader's commit time
	matched listMap[vid, match] // versions some read listed
	live    stampList[vid]      // matched versions whose writer is in the window, by its commit time
}

// match is what a condition knows about one version that matches it.
type match struct {
	n    int32 // reads in the window that listed it
	live bool  // in predRec.live
	at   int64 // its writer's commit time while live
}

// pref names one read by condition: a transaction and an index in its
// preds.
type pref struct{ txn, p int32 }

// cpred is one read by condition of a transaction in the window.
type cpred struct {
	pred  int32 // predRec position, 0 when the read has no condition id
	vids  []vid // versions it listed: the first nread from reads, then its own
	nread int
	stmt  int32
	q     int32
	snap  snapshot
}

// snapshot is a PostgreSQL snapshot, with xids cut to their low 32 bits
// like xmin. ok is false when it could not be parsed.
type snapshot struct {
	xmax uint32
	xip  []uint32 // sorted
	ok   bool
}

// parseSnapshot reads "xmin:xmax:xip1,xip2,...", as pg_current_snapshot()
// writes it.
func parseSnapshot(s string) snapshot {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return snapshot{}
	}
	xmax, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return snapshot{}
	}
	out := snapshot{xmax: uint32(xmax), ok: true}
	if parts[2] != "" {
		for _, x := range strings.Split(parts[2], ",") {
			v, err := strconv.ParseUint(x, 10, 64)
			if err != nil {
				return snapshot{}
			}
			out.xip = append(out.xip, uint32(v))
		}
		sort.Slice(out.xip, func(i, j int) bool { return out.xip[i] < out.xip[j] })
	}
	return out
}

// missed reports whether the snapshot proves that a transaction with these
// xids had not committed when it was taken: one of them is at or above
// xmax (it started later), or listed as running. xids within 2^31 of each
// other compare correctly across wraparound, which PostgreSQL guarantees
// for transactions that are still visible.
func (s *snapshot) missed(xids []uint32) bool {
	if !s.ok {
		return false
	}
	for _, x := range xids {
		if int32(x-s.xmax) >= 0 {
			return true
		}
		i := sort.Search(len(s.xip), func(i int) bool { return s.xip[i] >= x })
		if i < len(s.xip) && s.xip[i] == x {
			return true
		}
	}
	return false
}

func (c *Checker) predAt(p int32) *predRec { return c.preds.at(p) }

// predFor returns the position of a condition, adding it if needed. An
// empty id gives 0: such a read has no condition.
func (c *Checker) predFor(src uint32, id string) int32 {
	if id == "" {
		return 0
	}
	k := predKey{src, id}
	if p, ok := c.predIDs[k]; ok {
		return p
	}
	p := c.preds.alloc()
	k.id = strings.Clone(k.id) // not a slice of the transaction's history
	c.predAt(p).key = k
	c.predIDs[k] = p
	return p
}

// verPreds calls f for each condition known to match version k.
func (c *Checker) verPreds(k vid, f func(p int32)) {
	switch v := c.vpreds[k]; {
	case v > 0:
		f(v)
	case v < 0:
		for _, p := range c.psets.at(-v).keys {
			f(p)
		}
	}
}

func (c *Checker) addVerPred(k vid, p int32) {
	v, ok := c.vpreds[k]
	switch {
	case !ok:
		c.vpreds[k] = p
	case v > 0:
		set := c.psets.alloc()
		c.psets.at(set).put(v)
		c.psets.at(set).put(p)
		c.vpreds[k] = -set
	default:
		c.psets.at(-v).put(p)
	}
}

func (c *Checker) delVerPred(k vid, p int32) {
	v := c.vpreds[k]
	switch {
	case v == p:
		delete(c.vpreds, k)
	case v < 0:
		set := c.psets.at(-v)
		set.del(p)
		if set.len() == 1 {
			c.vpreds[k] = set.keys[0]
			set.reset()
			c.psets.release(-v)
		}
	}
}

// predEdge adds R -> W when reader r could not see version k, written by w.
func (c *Checker) predEdge(r pref, k vid, w wref) {
	rt, wt := c.txnAt(r.txn), c.txnAt(w.txn)
	if rt.node == wt.node || !wt.t.Start.Before(rt.t.Commit) {
		return
	}
	if c.tpreds[r.txn][r.p].snap.missed(wt.t.Xids) && c.addEdge(rt.node, wt.node, kPRW, k) &&
		rt.node != c.cur && wt.node != c.cur {
		c.others = append(c.others, rt.node)
	}
}

// goLive marks version k of condition p as written by w, a transaction in
// the window, and checks it against the readers that overlapped w.
func (c *Checker) goLive(p int32, k vid, w wref) {
	pr := c.predAt(p)
	m := pr.matched.ptr(k)
	if m == nil || m.live {
		return
	}
	wt := c.txnAt(w.txn).t
	m.live, m.at = true, stamp(wt.Commit)
	pr.live.insert(m.at, k)
	pr.readers.after(stamp(wt.Start), func(r pref) { c.predEdge(r, k, w) })
}

// writerArrived is called when the writer of version k joins the window.
func (c *Checker) writerArrived(k vid, w wref) {
	c.verPreds(k, func(p int32) { c.goLive(p, k, w) })
}

// writerGone is called when the writer of version k leaves the window.
func (c *Checker) writerGone(k vid) {
	c.verPreds(k, func(p int32) {
		pr := c.predAt(p)
		if m := pr.matched.ptr(k); m != nil && m.live {
			pr.live.remove(m.at, k)
			m.live = false
		}
	})
}

// addPreds indexes the reads by condition of transaction ti and adds the
// edges they make.
func (c *Checker) addPreds(ti int32) {
	tr := c.txnAt(ti)
	preds := c.tpreds[ti]
	for i := range preds {
		cp := &preds[i]
		if cp.pred == 0 {
			continue
		}
		pr := c.predAt(cp.pred)
		// The versions this read listed. A new one may show that an
		// earlier reader missed it.
		for _, k := range cp.vids {
			if m := pr.matched.ptr(k); m != nil {
				m.n++
				continue
			}
			pr.matched.put(k, match{n: 1})
			c.addVerPred(k, cp.pred)
			if w, ok := c.writerOf(k); ok {
				c.goLive(cp.pred, k, w)
			}
		}
		// This reader against the versions known to match, written by
		// transactions that committed after it started.
		r := pref{ti, int32(i)}
		pr.readers.insert(stamp(tr.t.Commit), r)
		pr.live.since(stamp(tr.t.Start), func(k vid) {
			if w, ok := c.writerOf(k); ok {
				c.predEdge(r, k, w)
			}
		})
	}
}

// removePreds forgets the reads by condition of transaction ti, which is
// leaving the window.
func (c *Checker) removePreds(ti int32) {
	preds, ok := c.tpreds[ti]
	if !ok {
		return
	}
	tr := c.txnAt(ti)
	for i := range preds {
		cp := &preds[i]
		if cp.pred == 0 {
			continue
		}
		pr := c.predAt(cp.pred)
		pr.readers.remove(stamp(tr.t.Commit), pref{ti, int32(i)})
		for _, k := range cp.vids {
			m := pr.matched.ptr(k)
			if m == nil {
				continue
			}
			if m.n--; m.n > 0 {
				continue
			}
			if m.live {
				pr.live.remove(m.at, k)
			}
			pr.matched.del(k)
			c.delVerPred(k, cp.pred)
		}
		if pr.readers.len() == 0 && pr.matched.len() == 0 {
			delete(c.predIDs, pr.key)
			pr.readers.reset()
			pr.live.reset()
			pr.matched.reset()
			pr.key = predKey{}
			c.preds.release(cp.pred)
		}
	}
}

// predReadOf finds a read by condition in node ni whose condition version
// k is known to match. For an rw-pred edge from ni on k, that is the read
// that missed k. It returns the transaction and the read, or false.
func (c *Checker) predReadOf(ni int32, k vid) (int32, *cpred, bool) {
	for _, ti := range c.nodeAt(ni).txns {
		preds := c.tpreds[ti]
		for i := range preds {
			cp := &preds[i]
			if cp.pred != 0 && c.predAt(cp.pred).matched.has(k) {
				return ti, cp, true
			}
		}
	}
	return 0, nil, false
}

// stamped is a value with a time.
type stamped[T comparable] struct {
	at int64
	v  T
}

// stampList keeps values sorted by time. Values arrive almost in time
// order, so an insert usually costs one comparison. A removed value leaves
// a zero in its place until there are many.
type stampList[T comparable] struct {
	items []stamped[T]
	dead  int
}

func (l *stampList[T]) insert(at int64, v T) {
	l.items = append(l.items, stamped[T]{at, v})
	for i := len(l.items) - 1; i > 0 && l.items[i-1].at > at; i-- {
		l.items[i], l.items[i-1] = l.items[i-1], l.items[i]
	}
}

// first returns the index of the first value at or after at.
func (l *stampList[T]) first(at int64) int {
	return sort.Search(len(l.items), func(i int) bool { return l.items[i].at >= at })
}

func (l *stampList[T]) remove(at int64, v T) {
	var zero T
	for i := l.first(at); i < len(l.items) && l.items[i].at == at; i++ {
		if l.items[i].v == v {
			l.items[i].v = zero
			l.dead++
			break
		}
	}
	if l.dead > 16 && 2*l.dead > len(l.items) {
		out := l.items[:0]
		for _, it := range l.items {
			if it.v != zero {
				out = append(out, it)
			}
		}
		clear(l.items[len(out):])
		l.items, l.dead = out, 0
	}
}

// since calls f for each value at or after at.
func (l *stampList[T]) since(at int64, f func(T)) {
	var zero T
	for i := l.first(at); i < len(l.items); i++ {
		if v := l.items[i].v; v != zero {
			f(v)
		}
	}
}

// after calls f for each value strictly after at.
func (l *stampList[T]) after(at int64, f func(T)) {
	if at == 1<<63-1 {
		return
	}
	l.since(at+1, f)
}

func (l *stampList[T]) len() int { return len(l.items) - l.dead }

func (l *stampList[T]) reset() { l.items, l.dead = nil, 0 }
