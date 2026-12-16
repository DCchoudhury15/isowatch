// Package checker finds isolation anomalies in a stream of committed
// transactions.
//
// It follows Adya's model (the same model used by tools like Elle). Between
// two transactions there can be three kinds of dependency edges:
//
//	ww: B overwrote a row version that A wrote.
//	wr: B read a row version that A wrote.
//	rw: A read a row version that B later replaced. (A did not see B's write.)
//
// If these edges form a cycle, the transactions could not have run one after
// another in any order. That cycle is the anomaly. Because IsoWatch knows the
// exact row versions (from PostgreSQL's xmin), every edge is a fact, not a
// guess.
//
// Transactions may arrive in any order. Edges are found from both sides, so a
// cycle is found when its last transaction arrives.
//
// A row version is named by the transaction's source (the PostgreSQL
// cluster), the table, the primary key and the xmin, so transactions from
// several clusters can share one Checker.
package checker

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DCchoudhury15/isowatch/history"
)

// EdgeKind is the kind of dependency between two transactions.
type EdgeKind string

const (
	WW EdgeKind = "ww"
	WR EdgeKind = "wr"
	RW EdgeKind = "rw"
	// PRW: A read rows chosen by a condition (for example a count, or a
	// check that finds nothing) and could not see a row B was writing that
	// matches it. Edge.Version is the row A missed. See pred.go.
	PRW EdgeKind = "rw-pred"
)

// GroupMode decides what one node in the graph stands for.
type GroupMode int

const (
	// ByTransaction makes each database transaction its own node. Cycles are
	// real isolation anomalies inside the database.
	ByTransaction GroupMode = iota
	// ByTrace puts every transaction from the same request (same trace id)
	// into one node. This finds anomalies across a whole request, for example
	// a read in one transaction and a write in a later transaction.
	ByTrace
)

// Options configure a Checker.
type Options struct {
	// Window is how long a committed transaction is kept. A cycle can only
	// form between transactions that overlap in time, so the window must be
	// longer than your longest transaction. Default: 2 minutes. With
	// ByTrace, a request that runs longer than the window keeps only its
	// transactions from the last Window.
	Window time.Duration
	// GroupBy decides what a node is. Default: ByTransaction.
	GroupBy GroupMode
	// MaxDepth limits cycle length. Default: 16.
	MaxDepth int
	// MaxVisit limits how many nodes one search may visit. Default: 10000.
	// All searches for one new transaction together visit at most 16 times
	// MaxVisit nodes, so a transaction linked to thousands of others cannot
	// stall the checker. Cycles of two are always found.
	MaxVisit int
	// IgnoreTables lists tables where anomalies are acceptable. An anomaly is
	// ignored when every row in its cycle belongs to one of these tables.
	// Use "schema.table" or just "table".
	IgnoreTables []string
	// IgnoreNames lists transaction names that are allowed to race. An
	// anomaly is ignored when any transaction in it has one of these names.
	IgnoreNames []string
	// Compact keeps less of each transaction. After Add, the Txn's Reads,
	// Writes and Preds are dropped (the checker keeps its own copy of what
	// it needs), and its statements are copied out of the strings they
	// came in, each distinct statement kept once; so are new row keys.
	// Anomaly.Txns then have no Reads, Writes or Preds. Add changes the
	// Txn it is given, so the caller must not use it afterwards (in a
	// capture.MultiSink, put a CheckerSink with Compact last).
	//
	// It is for a Txn decoded from one big string, like the collector's
	// history attribute: a string sliced out of it keeps all of it in
	// memory as long as the transaction is in the window.
	Compact bool
}

// Edge is one dependency between two nodes.
type Edge struct {
	From    string          `json:"from"`
	To      string          `json:"to"`
	Kind    EdgeKind        `json:"kind"`
	Version history.Version `json:"version"` // the row version that links them

	vk vid // Version, with the source
}

// kinds lists the edge kinds in the order an edgeSet prefers them.
var kinds = [4]EdgeKind{WW, WR, RW, PRW}

const (
	kWW = iota
	kWR
	kRW
	kPRW
)

// iedge is an edge inside the checker: node positions, the kind's index in
// kinds, and the version.
type iedge struct {
	from, to int32
	kind     uint8
	vk       vid
}

// edgeSet holds the edges from one node to another, at most one per kind.
//
// An rw-pred edge shares the version slot of the rw edge: it keeps its
// version there only while there is no rw edge, because best never picks
// it then. That keeps an edgeSet at 32 bytes; nodes hold a few inline.
type edgeSet struct {
	has [4]bool
	vk  [3]vid
}

// slot is the index in vk of an edge kind.
func slot(kind int) int { return min(kind, kRW) }

// best picks one edge between two nodes. It prefers ww, then wr, then rw,
// then rw by condition, so a cycle is labelled with the most specific
// anomaly.
func (s *edgeSet) best(from, to int32) iedge {
	for i := range kinds {
		if s.has[i] {
			return iedge{from: from, to: to, kind: uint8(i), vk: s.vk[slot(i)]}
		}
	}
	return iedge{}
}

// keepOnly drops the edges whose version is not in still. An rw-pred edge
// whose version was taken over by an rw edge that is now gone no longer
// knows its version, so it goes too: that can only hide an anomaly.
func (s *edgeSet) keepOnly(still map[vid]bool) {
	hadRW := s.has[kRW]
	for j := range s.vk {
		if s.has[j] && !still[s.vk[j]] {
			s.has[j] = false
		}
	}
	if s.has[kPRW] && (hadRW && !s.has[kRW] || !hadRW && !still[s.vk[kRW]]) {
		s.has[kPRW] = false
	}
}

func (s *edgeSet) empty() bool { return s.has == [4]bool{} }

// Stats are running counters.
type Stats struct {
	Txns       int64 `json:"txns"`
	Edges      int64 `json:"edges"`
	Anomalies  int64 `json:"anomalies"`
	Suppressed int64 `json:"suppressed"` // anomalies matched by an ignore rule
	Evicted    int64 `json:"evicted"`
	Live       int   `json:"live"`
}

// Checker is safe for concurrent use.
type Checker struct {
	opts Options

	mu sync.Mutex

	// The tables of store.go.
	names   names
	rowIDs  map[rowKey]uint32
	rows    slab[rowRec]
	txns    slab[txnRec]
	nodeIDs map[string]int32
	nodes   slab[nodeRec]
	vers    map[vid]int32
	vslab   slab[verRec]
	rsets   slab[listSet[int32]] // readers of versions with more than two
	predIDs map[predKey]int32    // conditions, see pred.go
	preds   slab[predRec]
	tpreds  map[int32][]cpred    // reads by condition of each transaction that has some
	vpreds  map[vid]int32        // conditions known to match a version: a position in preds, or minus one in psets
	psets   slab[listSet[int32]] // conditions of versions with more than one

	lastTable   string // the last table name looked up, and its number
	lastTableID uint32
	haveTable   bool

	reported   map[string]time.Time
	expiry     timeHeap[expiring] // one entry per transaction, by commit time
	reportedAt timeHeap[string]   // one entry per reported cycle
	lost       lostIndex
	stats      Stats
	visits     int64  // nodes visited by cycle searches so far (for tests)
	epoch      uint32 // marks nodes seen by the current search
	idBuf      []byte
	cur        int32             // the node of the transaction being added
	others     []int32           // readers of new edges between two other nodes, see Add
	stmts      map[string]string // statements kept once, with Compact
}

// New returns a Checker.
func New(opts Options) *Checker {
	if opts.Window <= 0 {
		opts.Window = 2 * time.Minute
	}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 16
	}
	if opts.MaxVisit <= 0 {
		opts.MaxVisit = 10000
	}
	return &Checker{
		opts:     opts,
		rowIDs:   map[rowKey]uint32{},
		nodeIDs:  map[string]int32{},
		vers:     map[vid]int32{},
		predIDs:  map[predKey]int32{},
		tpreds:   map[int32][]cpred{},
		vpreds:   map[vid]int32{},
		reported: map[string]time.Time{},
	}
}

// Stats returns a copy of the counters.
func (c *Checker) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Live = len(c.nodeIDs)
	return s
}

// nodeFor returns the node a transaction belongs to, adding it if needed.
func (c *Checker) nodeFor(t *history.Txn) int32 {
	if c.opts.GroupBy != ByTrace || t.TraceID == "" {
		if ni, ok := c.nodeIDs[t.ID]; ok {
			return ni
		}
		return c.newNode(t.ID)
	}
	// Look up "trace:<id>" without making the string; Go does not copy
	// a []byte turned into a string only for a map lookup.
	c.idBuf = append(append(c.idBuf[:0], "trace:"...), t.TraceID...)
	if ni, ok := c.nodeIDs[string(c.idBuf)]; ok {
		return ni
	}
	return c.newNode(string(c.idBuf))
}

// addToNode puts transaction ti into node ni.
func (c *Checker) addToNode(ni, ti int32) {
	n := c.nodeAt(ni)
	n.txns = append(n.txns, ti)
	if at := stamp(c.txnAt(ti).t.Commit); at > n.last {
		n.last = at
	}
	if n.xids != nil {
		c.addXids(ni, ti, 1)
	} else if len(n.txns) == 2 {
		n.xids = map[xidKey]int32{}
		for _, x := range n.txns {
			c.addXids(ni, x, 1)
		}
	}
}

// Add records a committed transaction and returns any new anomalies.
func (c *Checker) Add(t *history.Txn) []Anomaly {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.stats.Txns++
	ni := c.nodeFor(t)
	c.cur = ni
	ti := c.newTxn(t, ni)
	c.addToNode(ni, ti)
	tr := c.txnAt(ti) // no transaction is added until Add returns
	c.expiry.push(t.Commit, expiring{txn: ti, gen: tr.gen})
	src := tr.src

	// 1. Index the versions this transaction created. Transactions can
	// arrive in any order, so also link to anyone who already arrived and
	// read (wr) or replaced (ww) one of these versions.
	for i, w := range tr.writes {
		k, ok := w.created()
		if !ok {
			continue
		}
		vi := c.ver(k)
		v := c.verAt(vi)
		if v.writer.txn == 0 {
			v.writer = wref{ti, int32(i)}
			c.nodeAt(ni).vers = append(c.nodeAt(ni).vers, k)
			if len(c.vpreds) > 0 {
				c.writerArrived(k, v.writer)
			}
		}
		if o := c.nodeOf(v.over); o != 0 && o != ni {
			c.addEdge(ni, o, kWW, k)
		}
		c.readers(vi, func(rd int32) {
			if rd != ni {
				c.addEdge(ni, rd, kWR, k)
			}
		})
	}

	// 2. Reads: who wrote what we read (wr), and who replaced it (rw).
	for _, r := range tr.reads {
		if c.owns(ni, src, r.xmin) {
			continue // reading our own write is not a dependency
		}
		k := mkvid(r.row, r.xmin)
		vi := c.ver(k)
		if w := c.nodeOf(c.verAt(vi).writer); w != 0 && w != ni {
			c.addEdge(w, ni, kWR, k)
		}
		if !c.hasReader(vi, ni) {
			c.addReader(vi, ni)
			c.nodeAt(ni).vers = append(c.nodeAt(ni).vers, k)
		}
		if o := c.nodeOf(c.verAt(vi).over); o != 0 && o != ni {
			c.addEdge(ni, o, kRW, k)
		}
	}

	// 3. Writes: whose version we replaced (ww), and who had read it (rw).
	for i, w := range tr.writes {
		k, ok := w.replaced()
		if !ok {
			continue
		}
		// Updating a row twice in one transaction replaces our own first
		// version. Both versions share our xmin, so this is not a dependency
		// and must not mark us as the overwriter of that version.
		if c.owns(ni, src, w.oldXmin) {
			continue
		}
		vi := c.ver(k)
		v := c.verAt(vi)
		if v.over.txn == 0 {
			v.over = wref{ti, int32(i)}
			c.nodeAt(ni).vers = append(c.nodeAt(ni).vers, k)
		}
		if wr := c.nodeOf(v.writer); wr != 0 && wr != ni {
			c.addEdge(wr, ni, kWW, k)
		}
		c.readers(vi, func(rd int32) {
			if rd != ni {
				c.addEdge(rd, ni, kRW, k)
			}
		})
	}

	// 4. Reads by condition: who wrote rows they could not see.
	if len(t.Preds) > 0 {
		c.addPreds(ti)
	}
	c.lost.add(c, ti)

	// 5. Almost every new edge touches this node, so every new cycle
	// through those passes through it. Look for the shortest cycle through
	// each neighbor. A read by condition can also show that one earlier
	// transaction missed another's row (see pred.go); cycles through such
	// an edge pass through its reader, so search from there too.
	var found []Anomaly
	cycles := c.cyclesThrough(ni)
	if len(c.others) > 0 {
		starts := []int32{ni}
		for _, x := range c.others {
			if !contains32(starts, x) {
				starts = append(starts, x)
				cycles = append(cycles, c.cyclesThrough(x)...)
			}
		}
		c.others = c.others[:0]
	}
	for _, cyc := range cycles {
		if _, seen := c.reported[cyc.key]; seen {
			continue
		}
		c.reported[cyc.key] = t.Commit
		c.reportedAt.push(t.Commit, cyc.key)
		a := c.describe(cyc.edges)
		if c.ignored(a) {
			c.stats.Suppressed++
			continue
		}
		c.stats.Anomalies++
		found = append(found, a)
	}
	if c.opts.Compact {
		c.compact(t)
	}
	return found
}

// maxStmts caps how many distinct statements Compact keeps for sharing.
// Past it the table starts again; statements are then copied, not shared.
const maxStmts = 20000

// compact drops what the checker no longer needs from t, and copies the
// strings it keeps out of whatever they were sliced from.
func (c *Checker) compact(t *history.Txn) {
	t.Reads, t.Writes, t.Preds = nil, nil, nil
	if c.stmts == nil || len(c.stmts) >= maxStmts {
		c.stmts = make(map[string]string)
	}
	for i, q := range t.Statements {
		k, ok := c.stmts[q]
		if !ok {
			k = strings.Clone(q)
			c.stmts[k] = k
		}
		t.Statements[i] = k
	}
}

// ignored reports whether an ignore rule matches the anomaly.
func (c *Checker) ignored(a Anomaly) bool {
	for _, t := range a.Txns {
		if t.Name != "" && contains(c.opts.IgnoreNames, t.Name) {
			return true
		}
	}
	if len(c.opts.IgnoreTables) == 0 {
		return false
	}
	for _, e := range a.Edges {
		if !tableMatches(c.opts.IgnoreTables, e.Version.Table) {
			return false
		}
	}
	return true
}

// tableMatches matches "schema.table" against a list of "schema.table" or
// bare "table" names.
func tableMatches(list []string, qualified string) bool {
	bare := qualified
	if i := strings.LastIndexByte(qualified, '.'); i >= 0 {
		bare = qualified[i+1:]
	}
	for _, x := range list {
		if x == qualified || x == bare {
			return true
		}
	}
	return false
}

func contains32(xs []int32, x int32) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// addEdge adds an edge and reports whether it is new.
func (c *Checker) addEdge(from, to int32, kind uint8, k vid) bool {
	if from == to {
		return false
	}
	fn := c.nodeAt(from)
	s := fn.out.ptr(to)
	if s == nil {
		fn.out.put(to, edgeSet{})
		s = &fn.out.vals[len(fn.out.vals)-1]
	}
	if s.has[kind] {
		return false
	}
	if kind != kPRW || !s.has[kRW] {
		s.vk[slot(int(kind))] = k
	}
	s.has[kind] = true
	c.nodeAt(to).in.put(from)
	c.stats.Edges++
	return true
}

// edge turns an internal edge into an Edge.
func (c *Checker) edge(e iedge) Edge {
	return Edge{From: c.nodeAt(e.from).id, To: c.nodeAt(e.to).id, Kind: kinds[e.kind], Version: c.version(e.vk), vk: e.vk}
}

// perTargetMax sets the search budget of one Add: perTargetMax * MaxVisit
// node visits in all. A transaction linked to many others (for example a
// long report that read thousands of rows others had already replaced)
// would otherwise get a full search for each of them.
const perTargetMax = 16

// cycle is a cycle of edges and its key (see cycleKey).
type cycle struct {
	edges []iedge
	key   string
}

// cyclesThrough returns, for each out-neighbor X of n, the shortest cycle
// n -> X -> ... -> n (if one exists).
//
// Cycles of two (X has an edge straight back to n) are found first, for
// every X, without using the budget: most anomalies are cycles of two. Then
// each other X gets a search from X to n, until the budget is spent. A cycle
// that is not found because of the budget can only be missed, never made up.
func (c *Checker) cyclesThrough(ni int32) []cycle {
	n := c.nodeAt(ni)
	if n.out.len() == 0 || n.in.len() == 0 {
		return nil // a cycle through n needs an edge out and an edge in
	}
	var tbuf []int32
	targets := c.byID(&tbuf, n.out.keys) // deterministic results
	paths := make([][]iedge, len(targets))
	for i, x := range targets {
		if !n.in.has(x) {
			continue
		}
		if s := c.nodeAt(x).out.ptr(ni); s != nil {
			paths[i] = []iedge{s.best(x, ni)}
		}
	}
	budget := perTargetMax * c.opts.MaxVisit
	for i, x := range targets {
		if paths[i] == nil && budget > 0 {
			paths[i] = c.shortestPath(x, ni, &budget)
		}
	}
	var cycles []cycle
	var seen map[string]bool
	for i, path := range paths {
		if path == nil {
			continue
		}
		cyc := append([]iedge{n.out.ptr(targets[i]).best(ni, targets[i])}, path...)
		k := c.cycleKey(cyc)
		if !seen[k] {
			if seen == nil {
				seen = map[string]bool{}
			}
			seen[k] = true
			cycles = append(cycles, cycle{edges: cyc, key: k})
		}
	}
	return cycles
}

// shortestPath finds the shortest edge path from -> to with BFS. It visits
// at most MaxVisit nodes, and takes each visit from budget. Nodes seen by
// this search carry its epoch number, so nothing has to be cleared.
func (c *Checker) shortestPath(from, to int32, budget *int) []iedge {
	if from == to {
		return []iedge{}
	}
	c.epoch++
	if c.epoch == 0 { // wrapped around: clear every mark once
		for i := int32(1); i < c.nodes.n; i++ {
			c.nodeAt(i).mark = 0
		}
		c.epoch = 1
	}
	ep := c.epoch
	c.nodeAt(from).mark = ep
	frontier := []int32{from}
	var next, outs []int32
	visits := 0
	for depth := 1; depth < c.opts.MaxDepth && len(frontier) > 0; depth++ {
		next = next[:0]
		for _, id := range frontier {
			for _, o := range c.byID(&outs, c.nodeAt(id).out.keys) {
				on := c.nodeAt(o)
				if on.mark == ep {
					continue
				}
				visits++
				*budget--
				c.visits++
				if visits > c.opts.MaxVisit || *budget < 0 {
					return nil
				}
				on.mark, on.prev = ep, id
				if o == to {
					var path []iedge
					for cur := o; cur != from; cur = c.nodeAt(cur).prev {
						p := c.nodeAt(cur).prev
						path = append(path, c.nodeAt(p).out.ptr(cur).best(p, cur))
					}
					for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
						path[i], path[j] = path[j], path[i]
					}
					return path
				}
				next = append(next, o)
			}
		}
		frontier, next = next, frontier
	}
	return nil
}

// byID returns the nodes sorted by id, so a search goes the same way
// whatever order the edges were added in. It sorts a copy kept in *buf
// (so the caller can reuse it), and returns nodes itself when there is
// nothing to sort. The result must not be changed.
func (c *Checker) byID(buf *[]int32, nodes []int32) []int32 {
	if len(nodes) < 2 {
		return nodes
	}
	out := append((*buf)[:0], nodes...)
	sort.Slice(out, func(i, j int) bool { return c.nodeAt(out[i]).id < c.nodeAt(out[j]).id })
	*buf = out
	return out
}

// cycleKey names a cycle by its sorted node ids, so the same cycle found
// from two of its nodes is reported once.
func (c *Checker) cycleKey(cyc []iedge) string {
	ids := make([]string, 0, len(cyc))
	for _, e := range cyc {
		ids = append(ids, c.nodeAt(e.from).id)
	}
	sort.Strings(ids)
	return strings.Join(ids, "|")
}

// Evict drops transactions that committed more than Window before now.
// Call it on a timer (for example every few seconds) to bound memory. It
// only looks at the transactions that left the window, not at every
// transaction it holds.
//
// It returns how many nodes it removed. With ByTrace, a request that is
// still running keeps its node, and only its old transactions are dropped.
func (c *Checker) Evict(now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evictLocked(now)
}

func (c *Checker) evictLocked(now time.Time) int {
	cutoff := stamp(now.Add(-c.opts.Window))
	var whole, partial []int32
	removing := map[int32]bool{}
	gone := map[int32][]int32{}
	for {
		at, ok := c.expiry.oldest()
		if !ok || at >= cutoff {
			break
		}
		e := c.expiry.pop().v
		tr := c.txnAt(e.txn)
		if tr.gen != e.gen || tr.t == nil {
			continue // already gone with its node
		}
		ni := tr.node
		if removing[ni] {
			continue
		}
		if c.nodeAt(ni).last < cutoff {
			removing[ni] = true
			whole = append(whole, ni)
			continue
		}
		if gone[ni] == nil {
			partial = append(partial, ni)
		}
		gone[ni] = append(gone[ni], e.txn)
	}
	for _, ni := range whole {
		c.removeNode(ni)
	}
	for _, ni := range partial {
		if !removing[ni] {
			c.removeTxns(ni, gone[ni])
		}
	}
	for {
		at, ok := c.reportedAt.oldest()
		if !ok || at >= cutoff {
			break
		}
		k := c.reportedAt.pop().v
		if r, ok := c.reported[k]; ok && stamp(r) <= at {
			delete(c.reported, k)
		}
	}
	c.stats.Evicted += int64(len(whole))
	return len(whole)
}

// removeNode forgets a node and everything indexed under it.
func (c *Checker) removeNode(ni int32) {
	n := c.nodeAt(ni)
	for _, k := range n.vers {
		c.unindex(k, ni)
	}
	for _, from := range n.in.keys {
		c.nodeAt(from).out.del(ni)
	}
	for _, to := range n.out.keys {
		c.nodeAt(to).in.del(ni)
	}
	for _, ti := range n.txns {
		c.lost.remove(c, ti)
		if len(c.tpreds) > 0 {
			c.removePreds(ti)
		}
	}
	for _, ti := range n.txns {
		c.freeTxn(ti)
	}
	c.freeNode(ni)
}

// unindex removes a node from the record of one version.
func (c *Checker) unindex(k vid, ni int32) {
	vi, ok := c.vers[k]
	if !ok {
		return
	}
	v := c.verAt(vi)
	if c.nodeOf(v.writer) == ni {
		v.writer = wref{}
		if len(c.vpreds) > 0 {
			c.writerGone(k)
		}
	}
	if c.nodeOf(v.over) == ni {
		v.over = wref{}
	}
	c.delReader(vi, ni)
	c.dropVerIfUnused(k, vi)
}

// removeTxns drops some transactions from a node that stays (ByTrace: a
// request that runs longer than the window). Versions and edges that only
// the dropped transactions had are forgotten. An edge between two nodes is
// kept once per kind, so an edge that a remaining transaction could also
// justify may be dropped too. That can only hide an anomaly, never invent
// one.
func (c *Checker) removeTxns(ni int32, goneList []int32) {
	gone := make(map[int32]bool, len(goneList))
	for _, ti := range goneList {
		gone[ti] = true
	}
	n := c.nodeAt(ni)
	keep := make([]int32, 0, len(n.txns))
	for _, ti := range n.txns {
		if gone[ti] {
			c.lost.remove(c, ti)
			if len(c.tpreds) > 0 {
				c.removePreds(ti)
			}
			if n.xids != nil {
				c.addXids(ni, ti, -1)
			}
			continue
		}
		keep = append(keep, ti)
	}
	n.txns = keep

	still := map[vid]bool{}
	for _, ti := range keep {
		tr := c.txnAt(ti)
		for _, r := range tr.reads {
			still[mkvid(r.row, r.xmin)] = true
		}
		for _, w := range tr.writes {
			if k, ok := w.created(); ok {
				still[k] = true
			}
			if k, ok := w.replaced(); ok {
				still[k] = true
			}
		}
	}
	seen := make(map[vid]bool, len(n.vers))
	kept := n.vers[:0]
	for _, k := range n.vers {
		if seen[k] {
			continue
		}
		seen[k] = true
		if !still[k] {
			c.unindex(k, ni)
			continue
		}
		kept = append(kept, k)
		vi, ok := c.vers[k]
		if !ok {
			continue
		}
		v := c.verAt(vi)
		if c.nodeOf(v.writer) == ni && gone[v.writer.txn] {
			v.writer = wref{}
			if len(c.vpreds) > 0 {
				c.writerGone(k)
			}
		}
		if c.nodeOf(v.over) == ni && gone[v.over.txn] {
			v.over = wref{}
		}
		c.dropVerIfUnused(k, vi)
	}
	n.vers = kept

	// Going backwards, a deleted entry is replaced by one already seen.
	for i := n.out.len() - 1; i >= 0; i-- {
		to := n.out.keys[i]
		s := &n.out.vals[i]
		s.keepOnly(still)
		if s.empty() {
			n.out.del(to)
			c.nodeAt(to).in.del(ni)
		}
	}
	for i := n.in.len() - 1; i >= 0; i-- {
		from := n.in.keys[i]
		fn := c.nodeAt(from)
		s := fn.out.ptr(ni)
		if s != nil {
			s.keepOnly(still)
		}
		if s == nil || s.empty() {
			fn.out.del(ni)
			n.in.del(from)
		}
	}
	for _, ti := range goneList {
		c.freeTxn(ti)
	}
}
