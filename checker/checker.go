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
}

// Edge is one dependency between two nodes.
type Edge struct {
	From    string          `json:"from"`
	To      string          `json:"to"`
	Kind    EdgeKind        `json:"kind"`
	Version history.Version `json:"version"` // the row version that links them

	vk verKey // Version, with the source
}

// kinds lists the edge kinds in the order bestEdge prefers them. An
// edgeSet keeps one edge of each kind at the same index.
var kinds = [3]EdgeKind{WW, WR, RW}

func kindIndex(k EdgeKind) int {
	switch k {
	case WW:
		return 0
	case WR:
		return 1
	}
	return 2
}

// edgeSet holds the edges from one node to another, at most one per kind.
// From, To and Kind are known from where it is kept, so only the version
// of each edge is stored.
type edgeSet struct {
	has [3]bool
	vk  [3]verKey
}

// edge returns the edge of kind index i.
func (s *edgeSet) edge(from, to string, i int) Edge {
	return Edge{From: from, To: to, Kind: kinds[i], Version: s.vk[i].version(), vk: s.vk[i]}
}

// best picks one edge between two nodes. It prefers ww, then wr, then rw,
// so a cycle is labelled with the most specific anomaly.
func (s *edgeSet) best(from, to string) Edge {
	for i := range kinds {
		if s.has[i] {
			return s.edge(from, to, i)
		}
	}
	return Edge{}
}

func (s *edgeSet) empty() bool { return !s.has[0] && !s.has[1] && !s.has[2] }

type writeRef struct {
	node  string // "" when there is none
	txn   *history.Txn
	write *history.Write
}

// verInfo is what the checker knows about one row version: who created it,
// who replaced it first, and who read it.
type verInfo struct {
	writer     writeRef
	overwriter writeRef
	readers    smallMap[string, struct{}]
}

func (v *verInfo) unused() bool {
	return v.writer.node == "" && v.overwriter.node == "" && v.readers.len() == 0
}

type node struct {
	id         string
	txns       []*history.Txn
	xids       map[xidKey]int             // xids of all txns, only once there are two or more
	out        smallMap[string, *edgeSet] // to -> edges
	in         smallMap[string, struct{}] // nodes with an edge into this one
	versions   smallMap[verKey, struct{}] // versions this node is indexed under
	lastCommit time.Time
}

// xidKey is a transaction id on one source. Two clusters can use the same
// xid for different transactions.
type xidKey struct {
	src string
	xid uint32
}

// expiring is one transaction waiting to leave the window.
type expiring struct {
	n *node
	t *history.Txn
}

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

	mu         sync.Mutex
	nodes      map[string]*node
	vers       map[verKey]*verInfo
	reported   map[string]time.Time
	expiry     timeHeap[expiring] // one entry per transaction, by commit time
	reportedAt timeHeap[string]   // one entry per reported cycle
	lost       lostIndex
	stats      Stats
	visits     int64 // nodes visited by cycle searches so far (for tests)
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
		nodes:    map[string]*node{},
		vers:     map[verKey]*verInfo{},
		reported: map[string]time.Time{},
		lost:     newLostIndex(),
	}
}

// Stats returns a copy of the counters.
func (c *Checker) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Live = len(c.nodes)
	return s
}

func (c *Checker) nodeID(t *history.Txn) string {
	if c.opts.GroupBy == ByTrace && t.TraceID != "" {
		return "trace:" + t.TraceID
	}
	return t.ID
}

// ver returns the record of a version, creating it if needed.
func (c *Checker) ver(k verKey) *verInfo {
	v := c.vers[k]
	if v == nil {
		v = &verInfo{}
		c.vers[k] = v
	}
	return v
}

// writerOf returns who created a version, if that is known.
func (c *Checker) writerOf(k verKey) (writeRef, bool) {
	if v := c.vers[k]; v != nil && v.writer.node != "" {
		return v.writer, true
	}
	return writeRef{}, false
}

// replaced reports whether someone replaced a version.
func (c *Checker) replaced(k verKey) bool {
	v := c.vers[k]
	return v != nil && v.overwriter.node != ""
}

// add puts a transaction into the node.
func (n *node) add(t *history.Txn) {
	n.txns = append(n.txns, t)
	if t.Commit.After(n.lastCommit) {
		n.lastCommit = t.Commit
	}
	if n.xids != nil {
		n.addXids(t, 1)
	} else if len(n.txns) == 2 {
		n.xids = map[xidKey]int{}
		for _, x := range n.txns {
			n.addXids(x, 1)
		}
	}
}

func (n *node) addXids(t *history.Txn, d int) {
	for _, x := range t.Xids {
		k := xidKey{t.Source, x}
		if n.xids[k] += d; n.xids[k] <= 0 {
			delete(n.xids, k)
		}
	}
}

// owns reports whether any transaction in the node wrote the given xmin on
// the given source.
func (n *node) owns(src string, xmin uint32) bool {
	if n.xids != nil {
		return n.xids[xidKey{src, xmin}] > 0
	}
	for _, t := range n.txns {
		if t.Source == src && t.Owns(xmin) {
			return true
		}
	}
	return false
}

// Add records a committed transaction and returns any new anomalies.
func (c *Checker) Add(t *history.Txn) []Anomaly {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.stats.Txns++
	id := c.nodeID(t)
	n := c.nodes[id]
	if n == nil {
		n = &node{id: id}
		c.nodes[id] = n
	}
	n.add(t)
	c.expiry.push(t.Commit, expiring{n: n, t: t})
	src := t.Source

	// 1. Index the versions this transaction created. Transactions can
	// arrive in any order, so also link to anyone who already arrived and
	// read (wr) or replaced (ww) one of these versions.
	for i := range t.Writes {
		w := &t.Writes[i]
		v, ok := w.Created()
		if !ok {
			continue
		}
		k := vkey(src, v)
		vi := c.ver(k)
		if vi.writer.node == "" {
			vi.writer = writeRef{node: id, txn: t, write: w}
			n.versions.put(k, struct{}{})
		}
		if o := vi.overwriter.node; o != "" && o != id {
			c.addEdge(id, o, WW, k)
		}
		vi.readers.each(func(rd string, _ struct{}) {
			if rd != id {
				c.addEdge(id, rd, WR, k)
			}
		})
	}

	// 2. Reads: who wrote what we read (wr), and who replaced it (rw).
	for _, r := range t.Reads {
		if n.owns(src, r.Xmin) {
			continue // reading our own write is not a dependency
		}
		k := verKey{src: src, table: r.Table, key: r.Key, xmin: r.Xmin}
		vi := c.ver(k)
		if w := vi.writer.node; w != "" && w != id {
			c.addEdge(w, id, WR, k)
		}
		if _, ok := vi.readers.get(id); !ok {
			vi.readers.put(id, struct{}{})
			n.versions.put(k, struct{}{})
		}
		if o := vi.overwriter.node; o != "" && o != id {
			c.addEdge(id, o, RW, k)
		}
	}

	// 3. Writes: whose version we replaced (ww), and who had read it (rw).
	for i := range t.Writes {
		w := &t.Writes[i]
		v, ok := w.Replaced()
		if !ok {
			continue
		}
		// Updating a row twice in one transaction replaces our own first
		// version. Both versions share our xmin, so this is not a dependency
		// and must not mark us as the overwriter of that version.
		if n.owns(src, v.Xmin) {
			continue
		}
		k := vkey(src, v)
		vi := c.ver(k)
		if vi.overwriter.node == "" {
			vi.overwriter = writeRef{node: id, txn: t, write: w}
			n.versions.put(k, struct{}{})
		}
		if wr := vi.writer.node; wr != "" && wr != id {
			c.addEdge(wr, id, WW, k)
		}
		vi.readers.each(func(rd string, _ struct{}) {
			if rd != id {
				c.addEdge(rd, id, RW, k)
			}
		})
	}
	c.lost.add(c, n, t)

	// 4. Every new edge touches this node, so every new cycle passes
	// through it. Look for the shortest cycle through each neighbor.
	var found []Anomaly
	for _, cyc := range c.cyclesThrough(n) {
		key := cycleKey(cyc)
		if _, seen := c.reported[key]; seen {
			continue
		}
		c.reported[key] = t.Commit
		c.reportedAt.push(t.Commit, key)
		a := c.describe(cyc)
		if c.ignored(a) {
			c.stats.Suppressed++
			continue
		}
		c.stats.Anomalies++
		found = append(found, a)
	}
	return found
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

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func (c *Checker) addEdge(from, to string, kind EdgeKind, k verKey) {
	if from == to {
		return
	}
	fn, tn := c.nodes[from], c.nodes[to]
	if fn == nil || tn == nil {
		return
	}
	s, _ := fn.out.get(to)
	if s == nil {
		s = &edgeSet{}
		fn.out.put(to, s)
	}
	i := kindIndex(kind)
	if s.has[i] {
		return
	}
	s.has[i], s.vk[i] = true, k
	tn.in.put(from, struct{}{})
	c.stats.Edges++
}

// outEdge returns the best edge from one node to another.
func (c *Checker) outEdge(from *node, to string) (Edge, bool) {
	s, ok := from.out.get(to)
	if !ok {
		return Edge{}, false
	}
	return s.best(from.id, to), true
}

// perTargetMax sets the search budget of one Add: perTargetMax * MaxVisit
// node visits in all. A transaction linked to many others (for example a
// long report that read thousands of rows others had already replaced)
// would otherwise get a full search for each of them.
const perTargetMax = 16

// cyclesThrough returns, for each out-neighbor X of n, the shortest cycle
// n -> X -> ... -> n (if one exists).
//
// Cycles of two (X has an edge straight back to n) are found first, for
// every X, without using the budget: most anomalies are cycles of two. Then
// each other X gets a search from X to n, until the budget is spent. A cycle
// that is not found because of the budget can only be missed, never made up.
func (c *Checker) cyclesThrough(n *node) [][]Edge {
	if n.out.len() == 0 || n.in.len() == 0 {
		return nil // a cycle through n needs an edge out and an edge in
	}
	var cycles [][]Edge
	seen := map[string]bool{}
	targets := n.out.keyList()
	sort.Strings(targets) // deterministic results
	paths := make([][]Edge, len(targets))
	for i, x := range targets {
		if _, ok := n.in.get(x); !ok {
			continue
		}
		if xn := c.nodes[x]; xn != nil {
			if e, ok := c.outEdge(xn, n.id); ok {
				paths[i] = []Edge{e}
			}
		}
	}
	budget := perTargetMax * c.opts.MaxVisit
	for i, x := range targets {
		if paths[i] == nil && budget > 0 {
			paths[i] = c.shortestPath(x, n.id, &budget)
		}
	}
	for i, x := range targets {
		path := paths[i]
		if path == nil {
			continue
		}
		first, _ := c.outEdge(n, x)
		cyc := append([]Edge{first}, path...)
		k := cycleKey(cyc)
		if !seen[k] {
			seen[k] = true
			cycles = append(cycles, cyc)
		}
	}
	return cycles
}

// shortestPath finds the shortest edge path from -> to with BFS. It visits
// at most MaxVisit nodes, and takes each visit from budget.
func (c *Checker) shortestPath(from, to string, budget *int) []Edge {
	if from == to {
		return []Edge{}
	}
	type step struct {
		prev string
		edge Edge
	}
	parent := map[string]step{from: {}}
	frontier := []string{from}
	visits := 0
	for depth := 1; depth < c.opts.MaxDepth && len(frontier) > 0; depth++ {
		var next []string
		for _, id := range frontier {
			nd := c.nodes[id]
			if nd == nil {
				continue
			}
			outs := nd.out.keyList()
			sort.Strings(outs)
			for _, o := range outs {
				if _, ok := parent[o]; ok {
					continue
				}
				visits++
				*budget--
				c.visits++
				if visits > c.opts.MaxVisit || *budget < 0 {
					return nil
				}
				e, _ := c.outEdge(nd, o)
				parent[o] = step{prev: id, edge: e}
				if o == to {
					var path []Edge
					for cur := o; cur != from; cur = parent[cur].prev {
						path = append([]Edge{parent[cur].edge}, path...)
					}
					return path
				}
				next = append(next, o)
			}
		}
		frontier = next
	}
	return nil
}

func cycleKey(cyc []Edge) string {
	ids := make([]string, 0, len(cyc))
	for _, e := range cyc {
		ids = append(ids, e.From)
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
	cutoff := now.Add(-c.opts.Window)
	var whole []*node
	removing := map[*node]bool{}
	partial := map[*node]map[*history.Txn]bool{}
	for {
		at, ok := c.expiry.oldest()
		if !ok || !at.Before(cutoff) {
			break
		}
		e := c.expiry.pop().v
		n := e.n
		if c.nodes[n.id] != n || removing[n] {
			continue // already gone, or a newer node with the same id
		}
		if n.lastCommit.Before(cutoff) {
			removing[n] = true
			whole = append(whole, n)
			continue
		}
		if partial[n] == nil {
			partial[n] = map[*history.Txn]bool{}
		}
		partial[n][e.t] = true
	}
	for _, n := range whole {
		c.removeNode(n)
	}
	for n, gone := range partial {
		if !removing[n] {
			c.removeTxns(n, gone)
		}
	}
	for {
		at, ok := c.reportedAt.oldest()
		if !ok || !at.Before(cutoff) {
			break
		}
		k := c.reportedAt.pop().v
		if r, ok := c.reported[k]; ok && !r.After(at) {
			delete(c.reported, k)
		}
	}
	c.stats.Evicted += int64(len(whole))
	return len(whole)
}

// removeNode forgets a node and everything indexed under it.
func (c *Checker) removeNode(n *node) {
	id := n.id
	n.versions.each(func(k verKey, _ struct{}) { c.unindex(k, id) })
	n.in.each(func(from string, _ struct{}) {
		if fn := c.nodes[from]; fn != nil {
			fn.out.del(id)
		}
	})
	n.out.each(func(to string, _ *edgeSet) {
		if tn := c.nodes[to]; tn != nil {
			tn.in.del(id)
		}
	})
	for _, t := range n.txns {
		c.lost.remove(c, t)
	}
	delete(c.nodes, id)
}

// unindex removes a node from the record of one version.
func (c *Checker) unindex(k verKey, id string) {
	v := c.vers[k]
	if v == nil {
		return
	}
	if v.writer.node == id {
		v.writer = writeRef{}
	}
	if v.overwriter.node == id {
		v.overwriter = writeRef{}
	}
	v.readers.del(id)
	if v.unused() {
		delete(c.vers, k)
	}
}

// removeTxns drops some transactions from a node that stays (ByTrace: a
// request that runs longer than the window). Versions and edges that only
// the dropped transactions had are forgotten. An edge between two nodes is
// kept once per kind, so an edge that a remaining transaction could also
// justify may be dropped too. That can only hide an anomaly, never invent
// one.
func (c *Checker) removeTxns(n *node, gone map[*history.Txn]bool) {
	keep := make([]*history.Txn, 0, len(n.txns))
	for _, t := range n.txns {
		if gone[t] {
			c.lost.remove(c, t)
			if n.xids != nil {
				n.addXids(t, -1)
			}
			continue
		}
		keep = append(keep, t)
	}
	n.txns = keep

	still := map[verKey]bool{}
	for _, t := range keep {
		for _, r := range t.Reads {
			still[vkey(t.Source, r.Version())] = true
		}
		for _, w := range t.Writes {
			if v, ok := w.Created(); ok {
				still[vkey(t.Source, v)] = true
			}
			if v, ok := w.Replaced(); ok {
				still[vkey(t.Source, v)] = true
			}
		}
	}
	for _, k := range n.versions.keyList() {
		if !still[k] {
			c.unindex(k, n.id)
			n.versions.del(k)
			continue
		}
		v := c.vers[k]
		if v == nil {
			continue
		}
		if v.writer.node == n.id && gone[v.writer.txn] {
			v.writer = writeRef{}
		}
		if v.overwriter.node == n.id && gone[v.overwriter.txn] {
			v.overwriter = writeRef{}
		}
		if v.unused() {
			delete(c.vers, k)
		}
	}
	for _, to := range n.out.keyList() {
		s, _ := n.out.get(to)
		for i := range s.has {
			if s.has[i] && !still[s.vk[i]] {
				s.has[i] = false
			}
		}
		if s.empty() {
			n.out.del(to)
			if tn := c.nodes[to]; tn != nil {
				tn.in.del(n.id)
			}
		}
	}
	for _, from := range n.in.keyList() {
		fn := c.nodes[from]
		if fn == nil {
			n.in.del(from)
			continue
		}
		s, ok := fn.out.get(n.id)
		if ok {
			for i := range s.has {
				if s.has[i] && !still[s.vk[i]] {
					s.has[i] = false
				}
			}
		}
		if !ok || s.empty() {
			fn.out.del(n.id)
			n.in.del(from)
		}
	}
}
