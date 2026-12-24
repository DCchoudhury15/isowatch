package checker

import (
	"fmt"
	"strings"
	"time"

	"github.com/DCchoudhury15/isowatch/history"
)

// Kind names an anomaly. The G-names come from Adya's thesis.
type Kind string

const (
	// LostUpdate: a transaction overwrote a row based on an old read, so
	// another transaction's write to that row was silently lost. (G-single
	// where every edge is on the same row.)
	LostUpdate Kind = "lost-update"
	// WriteSkew: two transactions each read what the other one changed, then
	// both wrote. Each decision was based on stale data. (G2-item, 2 txns.)
	WriteSkew Kind = "write-skew"
	// GSingle: a cycle with exactly one rw edge (read skew and similar).
	GSingle Kind = "G-single"
	// G2Item: a cycle with two or more rw edges.
	G2Item Kind = "G2-item"
	// G2: like G2-item, but some rw edge is a read by condition (a
	// phantom), longer than two transactions.
	G2 Kind = "G2"
	// G1c: a cycle of ww and wr edges only. PostgreSQL should never allow it.
	G1c Kind = "G1c"
	// G0: a cycle of ww edges only (dirty write). PostgreSQL should never allow it.
	G0 Kind = "G0"
)

// Anomaly is one cycle found in the graph.
type Anomaly struct {
	Kind Kind `json:"kind"`
	// Unexpected is true when every transaction in the cycle ran at an
	// isolation level that should have prevented this anomaly. That points to
	// a database bug or a gap in what IsoWatch captured.
	Unexpected bool `json:"unexpected"`
	// Edges in cycle order. Edges[i].To == Edges[i+1].From.
	Edges []Edge `json:"edges"`
	// Txns in cycle order, one per node. In ByTrace mode a node can hold
	// several transactions; the first one is listed here.
	Txns []*history.Txn `json:"txns"`
	// SkippedVersions is, for a lost update, how many newer versions of the
	// row the stale writer replaced without ever seeing them. 0 when unknown.
	SkippedVersions int `json:"skipped_versions,omitempty"`
	// Phantom is true when a read by condition (for example a count) in
	// the cycle could not see a row another transaction in it was writing:
	// an edge of kind rw-pred.
	Phantom bool `json:"phantom,omitempty"`
	// Summary is a one line, plain English description.
	Summary string `json:"summary"`
	// Steps explain the cycle, two per edge: what each transaction did to
	// the row version that links them, and with which SQL.
	Steps []Step `json:"steps"`
	// Fix is a plain English suggestion for how to fix it.
	Fix string `json:"fix"`
}

// Step is one action by one transaction in an anomaly.
type Step struct {
	Trace  string `json:"trace,omitempty"`
	Txn    string `json:"txn"`
	Name   string `json:"name,omitempty"`
	Action string `json:"action"` // "read", "wrote", "replaced" or "missed"
	Table  string `json:"table"`
	Key    string `json:"key"`
	Xmin   uint32 `json:"xmin"`
	SQL    string `json:"sql,omitempty"`
}

// String renders a step as one line.
func (s Step) String() string {
	who := "txn " + shortID(s.Txn)
	if s.Name != "" {
		who = s.Name + " (" + who + ")"
	}
	if s.Trace != "" {
		who += " in trace " + shortID(s.Trace)
	}
	line := fmt.Sprintf("%s %s %s(%s) version %d", who, s.Action, s.Table, s.Key, s.Xmin)
	if s.SQL != "" {
		line += ": " + s.SQL
	}
	return line
}

// Names returns the distinct transaction names involved, in cycle order.
func (a Anomaly) Names() []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range a.Txns {
		if t.Name != "" && !seen[t.Name] {
			seen[t.Name] = true
			out = append(out, t.Name)
		}
	}
	return out
}

// TraceIDs returns the distinct trace ids involved, in cycle order.
func (a Anomaly) TraceIDs() []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range a.Txns {
		if t.TraceID != "" && !seen[t.TraceID] {
			seen[t.TraceID] = true
			out = append(out, t.TraceID)
		}
	}
	return out
}

func (c *Checker) describe(cyc []iedge) Anomaly {
	a := Anomaly{Edges: make([]Edge, len(cyc))}
	for i, e := range cyc {
		a.Edges[i] = c.edge(e)
		if n := c.nodeAt(e.from); len(n.txns) > 0 {
			a.Txns = append(a.Txns, c.txnAt(n.txns[0]).t)
		}
	}

	rw := 0
	allWW := true
	sameRow := true
	first := a.Edges[0].Version
	for _, e := range a.Edges {
		if e.Kind == RW || e.Kind == PRW {
			rw++
		}
		if e.Kind == PRW {
			a.Phantom = true
		}
		if e.Kind != WW {
			allWW = false
		}
		if e.Version.Table != first.Table || e.Version.Key != first.Key {
			sameRow = false
		}
	}

	switch {
	case rw == 0 && allWW:
		a.Kind = G0
	case rw == 0:
		a.Kind = G1c
	case sameRow && !a.Phantom:
		// On a single row, the only way to get a cycle with an rw edge is
		// for someone to overwrite a version they did not see.
		a.Kind = LostUpdate
	case rw == 1:
		a.Kind = GSingle
	case len(cyc) == 2:
		a.Kind = WriteSkew
	case a.Phantom:
		a.Kind = G2
	default:
		a.Kind = G2Item
	}

	if c.opts.GroupBy == ByTransaction {
		a.Unexpected = true
		for _, t := range a.Txns {
			if !forbids(t.Isolation, a.Kind) {
				a.Unexpected = false
				break
			}
		}
	}

	if a.Kind == LostUpdate {
		a.SkippedVersions = c.skippedIn(cyc)
	}
	for _, e := range cyc {
		a.Steps = append(a.Steps, c.stepsFor(e)...)
	}
	var h hint
	if !a.Phantom {
		h.rw, h.ww, h.stale = c.staleWrite(cyc)
	}
	h.lock, h.lockSQL, h.inWrite, h.haveLock = c.lockRow(cyc)
	a.Summary = summarize(a, h)
	a.Fix = fixFor(a, h)
	return a
}

// hint is what describe finds in the checker's records for the summary and
// the fix.
type hint struct {
	// stale: edge rw is a read that missed edge ww's writer's change, and
	// edge ww is the same statement replacing that writer's version of
	// another row (see staleWrite).
	stale  bool
	rw, ww int
	// inWrite: a read that saw a version someone else was replacing was
	// made by a statement that also wrote (lockSQL), so it cannot take a
	// lock of its own. haveLock: that statement wrote lock, a row every
	// transaction of the cycle writes, so locking it first makes them take
	// turns (see lockRow).
	inWrite  bool
	lockSQL  string
	lock     history.Version
	haveLock bool
}

// readOf returns the transaction and statement run that made the read of
// edge e (an rw or rw-pred edge).
func (c *Checker) readOf(e iedge) (int32, int32, bool) {
	if e.kind == kPRW {
		if ti, cp, ok := c.predReadOf(e.from, e.vk); ok {
			return ti, cp.stmt, true
		}
		return 0, 0, false
	}
	for _, ti := range c.nodeAt(e.from).txns {
		for _, r := range c.txnAt(ti).reads {
			if mkvid(r.row, r.xmin) == e.vk {
				return ti, r.stmt, true
			}
		}
	}
	return 0, 0, false
}

// staleWrite finds, in a cycle, a transaction R that read a row before W
// changed it (edge rw, R -> W) and then, in the same statement run,
// replaced W's version of another row (edge ww, W -> R): UPDATE label SET
// n = (SELECT count(*) ... JOIN issue ...) writing a count that misses an
// issue W closed. The value R wrote was computed from what it read, so it
// is stale.
func (c *Checker) staleWrite(cyc []iedge) (rw, ww int, ok bool) {
	for i, e := range cyc {
		if e.kind != kRW {
			continue
		}
		ti, stmt, ok := c.readOf(e)
		if !ok {
			continue
		}
		for j, o := range cyc {
			if o.kind != kWW || o.from != e.to || o.to != e.from {
				continue
			}
			for _, w := range c.txnAt(ti).writes {
				if v, ok := w.replaced(); ok && v == o.vk && w.stmt == stmt {
					return i, j, true
				}
			}
		}
	}
	return 0, 0, false
}

// lockRow finds a read in the cycle that saw a version someone else was
// replacing, made by a statement that also wrote: UPDATE label SET n =
// (SELECT count(*) ...) reads issues and writes the label. Such a read
// cannot take a lock of its own (inWrite). When that statement wrote a
// row that every transaction of the cycle writes, locking that row at the
// start of the transaction makes them take turns (ok).
func (c *Checker) lockRow(cyc []iedge) (row history.Version, sql string, inWrite, ok bool) {
	for _, e := range cyc {
		if e.kind != kRW && e.kind != kPRW {
			continue
		}
		ti, stmt, found := c.readOf(e)
		if !found {
			continue
		}
		tr := c.txnAt(ti)
		for _, w := range tr.writes {
			if w.stmt != stmt {
				continue
			}
			if !inWrite {
				inWrite, sql = true, tr.t.Statement(int(w.q))
			}
			r, v, has := w.newRow, w.newXmin, w.newXmin != 0
			if !has {
				r, v, has = w.oldRow, w.oldXmin, w.oldXmin != 0
			}
			if has && c.allWrite(cyc, r) {
				return c.version(mkvid(r, v)), tr.t.Statement(int(w.q)), true, true
			}
		}
	}
	return history.Version{}, sql, inWrite, false
}

// allWrite reports whether every node of the cycle wrote row r.
func (c *Checker) allWrite(cyc []iedge, r uint32) bool {
	for _, e := range cyc {
		wrote := false
		for _, ti := range c.nodeAt(e.from).txns {
			for _, w := range c.txnAt(ti).writes {
				if (w.oldXmin != 0 && w.oldRow == r) || (w.newXmin != 0 && w.newRow == r) {
					wrote = true
				}
			}
		}
		if !wrote {
			return false
		}
	}
	return true
}

// stepsFor explains one edge: what its two transactions did to the version
// that links them.
func (c *Checker) stepsFor(e iedge) []Step {
	var fromAct, toAct string
	switch e.kind {
	case kWR:
		fromAct, toAct = "wrote", "read"
	case kWW:
		fromAct, toAct = "wrote", "replaced"
	case kRW:
		fromAct, toAct = "read", "replaced"
	case kPRW:
		fromAct, toAct = "missed", "wrote"
	}
	return []Step{c.step(e.from, e.vk, fromAct), c.step(e.to, e.vk, toAct)}
}

// step finds which transaction in a node did the action on version k, and
// its SQL. k also names the source: a node of a request that used two
// clusters can hold the same table, key and xmin on both.
func (c *Checker) step(ni int32, k vid, action string) Step {
	v := c.version(k)
	st := Step{Action: action, Table: v.Table, Key: v.Key, Xmin: v.Xmin}
	n := c.nodeAt(ni)
	fill := func(t *history.Txn, q int32) {
		st.Txn, st.Trace, st.Name, st.SQL = t.ID, t.TraceID, t.Name, t.Statement(int(q))
	}
	if action == "missed" {
		if ti, cp, ok := c.predReadOf(ni, k); ok {
			fill(c.txnAt(ti).t, cp.q)
			return st
		}
	}
	for _, ti := range n.txns {
		tr := c.txnAt(ti)
		switch action {
		case "read":
			for _, r := range tr.reads {
				if mkvid(r.row, r.xmin) == k {
					fill(tr.t, r.q)
					return st
				}
			}
		case "wrote":
			for _, w := range tr.writes {
				if cv, ok := w.created(); ok && cv == k {
					fill(tr.t, w.q)
					return st
				}
			}
		case "replaced":
			for _, w := range tr.writes {
				if rv, ok := w.replaced(); ok && rv == k {
					fill(tr.t, w.q)
					return st
				}
			}
		}
	}
	if len(n.txns) > 0 {
		t := c.txnAt(n.txns[0]).t
		st.Txn, st.Trace, st.Name = t.ID, t.TraceID, t.Name
	}
	return st
}

// staleReads returns the reads that saw a version someone else was
// replacing: the read side of each rw edge, one per SQL statement. These
// are the statements that usually need a lock. Steps come in pairs, two per
// edge.
func staleReads(a Anomaly) []Step {
	var out []Step
	seen := map[string]bool{}
	for i, e := range a.Edges {
		if (e.Kind != RW && e.Kind != PRW) || 2*i >= len(a.Steps) {
			continue
		}
		if st := a.Steps[2*i]; st.SQL != "" && !seen[st.SQL] {
			seen[st.SQL] = true
			out = append(out, st)
		}
	}
	return out
}

func quoteList(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = "\"" + strings.TrimSpace(x) + "\""
	}
	return strings.Join(q, " and ")
}

// fixFor suggests a fix in plain English.
func fixFor(a Anomaly, h hint) string {
	if a.Kind == G0 || a.Kind == G1c {
		return "PostgreSQL should never allow this. Check for writes IsoWatch could not see (untracked statements or other apps writing the same rows). If there are none, it may be a database bug."
	}
	fix := oneTxnFix(a, h)
	if splitRead(a) {
		fix = "The read and the write ran in two separate transactions, where no lock and no isolation level can help. Put both into one transaction first. " + fix
	}
	return fix
}

// oneTxnFix suggests a fix for transactions that both read and wrote.
func oneTxnFix(a Anomaly, h hint) string {
	if a.Phantom {
		return phantomFix(a, h)
	}
	if h.inWrite && !h.haveLock && (a.Kind == GSingle || a.Kind == WriteSkew || a.Kind == G2Item) {
		return fmt.Sprintf("The read %s is part of a statement that writes, so it cannot take a lock of its own. "+
			"Lock one row that every one of these transactions changes at the start of the transaction (SELECT ... FOR UPDATE), so they run one at a time. "+
			"Or run these transactions at SERIALIZABLE and retry when PostgreSQL returns error 40001.", quoteList([]string{h.lockSQL}))
	}
	if h.haveLock && (a.Kind == GSingle || a.Kind == WriteSkew || a.Kind == G2Item) {
		x := h.lock
		return fmt.Sprintf("The read %s is part of the statement that writes %s(%s), so it cannot take a lock of its own. "+
			"Lock %s(%s) at the start of the transaction (SELECT ... FROM %s WHERE ... FOR UPDATE), so every transaction that changes it runs one at a time and reads after the one before it committed. "+
			"Or keep the stored value with a relative update (for example SET n = n + 1) instead of computing it again. Or run these transactions at SERIALIZABLE and retry when PostgreSQL returns error 40001.",
			quoteList([]string{h.lockSQL}), x.Table, x.Key, x.Table, x.Key, x.Table)
	}
	lock := lockAdvice(a)
	switch a.Kind {
	case LostUpdate:
		return lock + ". Or write it as one relative update (for example SET balance = balance + $1) instead of reading and then writing. Or run these transactions at REPEATABLE READ or SERIALIZABLE and retry when PostgreSQL returns error 40001."
	case WriteSkew:
		return "Each transaction made its decision from rows the other one was changing. " + lock + ". Or enforce the rule with a database constraint. Or run these transactions at SERIALIZABLE and retry when PostgreSQL returns error 40001."
	default: // GSingle, G2Item
		return "Run these transactions at SERIALIZABLE and retry when PostgreSQL returns error 40001. Or: " + strings.ToLower(lock[:1]) + lock[1:] + "."
	}
}

// forbids reports whether a PostgreSQL isolation level prevents an anomaly.
// PostgreSQL's "repeatable read" is snapshot isolation.
func forbids(iso string, k Kind) bool {
	iso = strings.ToLower(strings.TrimSpace(iso))
	switch k {
	case G0, G1c:
		return iso == "read committed" || iso == "repeatable read" || iso == "serializable"
	case LostUpdate, GSingle:
		return iso == "repeatable read" || iso == "serializable"
	case WriteSkew, G2Item, G2:
		return iso == "serializable"
	}
	return false
}

// phantomFix suggests a fix for a cycle with a read by condition. Locking
// the rows read does not help there: the row that was missed did not exist
// for the reader yet.
func phantomFix(a Anomaly, h hint) string {
	lock := "Before the read, lock one row that every transaction changing this group of rows also locks or updates (SELECT ... FOR UPDATE on the parent row), so they run one at a time."
	row, found := h.lock, h.haveLock
	for _, e := range a.Edges {
		if e.Kind == WW {
			row, found = e.Version, true
			break
		}
	}
	if found {
		lock = fmt.Sprintf("Lock %s(%s) before the read, at the start of the transaction (SELECT ... FROM %s WHERE ... FOR UPDATE), so every transaction that changes it and its rows in %s runs one at a time.",
			row.Table, row.Key, row.Table, missedTable(a))
	}
	var reads []string
	for _, st := range staleReads(a) {
		reads = append(reads, st.SQL)
	}
	what := "A read by condition"
	if len(reads) > 0 {
		what = "The read " + quoteList(reads)
	}
	what += " cannot see or lock rows that other transactions are adding at the same time, and FOR UPDATE does not change that. "
	const serial = " Or run these transactions at SERIALIZABLE and retry when PostgreSQL returns error 40001."
	if onlyAdded(a) {
		// Each one checked, then added a row the other's check missed: a
		// double booking. Nothing was overwritten.
		return what + "If only one such row may exist, a unique index (or an exclusion constraint) over the columns the check looks at makes PostgreSQL refuse the second one. " +
			lock + serial
	}
	return what + lock + " Or keep the stored value with a relative update (for example SET n = n + 1) instead of counting again." + serial
}

// onlyAdded reports whether every edge of a cycle is a read by condition
// that missed a row another transaction added.
func onlyAdded(a Anomaly) bool {
	for _, e := range a.Edges {
		if e.Kind != PRW {
			return false
		}
	}
	return len(a.Edges) > 0
}

// missedTable returns the table of the first row a read by condition
// missed.
func missedTable(a Anomaly) string {
	for _, e := range a.Edges {
		if e.Kind == PRW {
			return e.Version.Table
		}
	}
	return "the table read"
}

// phantomSummary describes the first rw-pred edge of a cycle.
func phantomSummary(a Anomaly) string {
	for i, e := range a.Edges {
		if e.Kind != PRW {
			continue
		}
		reader, writer := a.Txns[i], a.Txns[(i+1)%len(a.Txns)]
		missed := fmt.Sprintf("%s(%s)", e.Version.Table, e.Version.Key)
		s := fmt.Sprintf("%s read rows of %s chosen by a condition (for example a count, or a check that finds nothing) but could not see %s, which %s was writing at the same time", label(reader), e.Version.Table, missed, label(writer))
		// The usual case: the reader then overwrote a row the writer had
		// changed, with a value computed from its stale read.
		for _, o := range a.Edges {
			if o.Kind == WW && o.From == e.To && o.To == e.From {
				return fmt.Sprintf("Stale value written to %s(%s): %s, then replaced %s's version of %s(%s), so %s's change to it is lost.",
					o.Version.Table, o.Version.Key, s, label(writer), o.Version.Table, o.Version.Key, label(writer))
			}
		}
		return s + "."
	}
	return ""
}

// baseRead returns the last read of the replaced row made before write w
// of transaction tr, or -1 if the transaction never read that row first (a
// blind write).
func baseRead(tr *txnRec, w cwrite) int {
	best := -1
	for i, r := range tr.reads {
		if r.row == w.oldRow && r.stmt < w.stmt && !tr.t.Owns(r.xmin) {
			if best < 0 || r.stmt > tr.reads[best].stmt {
				best = i
			}
		}
	}
	return best
}

// basedOn returns the read a write was based on, or a zero rref.
//
// It is baseRead, and in ByTrace mode a request can read a row in one
// transaction and write it in a later one (for example two statements run
// outside a transaction). When the transaction did not read the row
// itself, the last read of the row by a transaction of the same request,
// on the same cluster, that committed before it started counts as the
// base. A read that may have overlapped it is not used: missing a base
// read can only make counts smaller, never invent an anomaly.
func (c *Checker) basedOn(ref wref) rref {
	tr := c.txnAt(ref.txn)
	w := tr.writes[ref.w]
	if r := baseRead(tr, w); r >= 0 {
		return rref{ref.txn, int32(r)}
	}
	if c.opts.GroupBy != ByTrace {
		return rref{}
	}
	n := c.nodeAt(tr.node)
	if len(n.txns) < 2 {
		return rref{}
	}
	var best rref
	var bestAt time.Time
	var bestStmt int32
	for _, oi := range n.txns {
		o := c.txnAt(oi)
		if o.t == tr.t || o.src != tr.src || o.t.Commit.IsZero() || o.t.Commit.After(tr.t.Start) {
			continue
		}
		for i, r := range o.reads {
			if r.row != w.oldRow {
				continue
			}
			if best.txn == 0 || o.t.Commit.After(bestAt) || (o.t.Commit.Equal(bestAt) && r.stmt > bestStmt) {
				best, bestAt, bestStmt = rref{oi, int32(i)}, o.t.Commit, r.stmt
			}
		}
	}
	return best
}

// readVersion returns the version a read saw.
func (c *Checker) readVersion(b rref) vid {
	r := c.txnAt(b.txn).reads[b.r]
	return mkvid(r.row, r.xmin)
}

// skippedRange appends to dst the versions a write replaced without
// seeing: every version after the one it read, up to and including the
// one it replaced. It appends nothing when the write was up to date or
// blind.
func (c *Checker) skippedRange(ref wref, dst []vid) []vid {
	tr := c.txnAt(ref.txn)
	w := tr.writes[ref.w]
	if w.oldXmin == 0 || tr.t.Owns(w.oldXmin) {
		return dst
	}
	b := c.basedOn(ref)
	if b.txn == 0 {
		return dst
	}
	seen := c.txnAt(b.txn).reads[b.r].xmin
	if seen == w.oldXmin {
		return dst
	}
	cur := mkvid(w.oldRow, w.oldXmin)
	for steps := 0; steps < 100000 && cur.xmin() != seen; steps++ {
		dst = append(dst, cur)
		prev, ok := c.writerOf(cur)
		if !ok {
			break // older history was evicted or never captured
		}
		pw := c.txnAt(prev.txn).writes[prev.w]
		if pw.oldXmin == 0 {
			break
		}
		cur = mkvid(pw.oldRow, pw.oldXmin)
	}
	return dst
}

// skippedIn finds the stale writer in a lost update cycle and returns how
// many versions it skipped.
func (c *Checker) skippedIn(cyc []iedge) int {
	best := 0
	var buf []vid
	for _, e := range cyc {
		for _, ti := range c.nodeAt(e.from).txns {
			for i := range c.txnAt(ti).writes {
				buf = c.skippedRange(wref{ti, int32(i)}, buf[:0])
				if len(buf) > best {
					best = len(buf)
				}
			}
		}
	}
	return best
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func label(t *history.Txn) string {
	if t == nil {
		return "?"
	}
	if t.TraceID != "" {
		return "trace " + shortID(t.TraceID)
	}
	return "txn " + shortID(t.ID)
}

func summarize(a Anomaly, h hint) string {
	if len(a.Txns) == 0 {
		return string(a.Kind)
	}
	row := fmt.Sprintf("%s(%s)", a.Edges[0].Version.Table, a.Edges[0].Version.Key)
	var s string
	switch a.Kind {
	case LostUpdate:
		s = fmt.Sprintf("Lost update on %s: a transaction wrote this row based on an old read and replaced %d newer version(s) it never saw.", row, max(a.SkippedVersions, 1))
	case WriteSkew:
		s = fmt.Sprintf("Write skew between %s and %s: each one read data the other was changing, then both wrote.", label(a.Txns[0]), label(a.Txns[1]))
	case GSingle:
		s = fmt.Sprintf("Read skew style anomaly (G-single) across %d transactions starting at %s.", len(a.Txns), row)
	case G2Item:
		s = fmt.Sprintf("Anti-dependency cycle (G2-item) across %d transactions starting at %s.", len(a.Txns), row)
	case G2:
		s = fmt.Sprintf("Anti-dependency cycle with a read by condition (G2) across %d transactions starting at %s.", len(a.Txns), row)
	case G1c:
		s = fmt.Sprintf("Circular information flow (G1c) across %d transactions. PostgreSQL should prevent this.", len(a.Txns))
	case G0:
		s = fmt.Sprintf("Dirty write cycle (G0) across %d transactions. PostgreSQL should prevent this.", len(a.Txns))
	}
	if h.stale && h.rw < len(a.Txns) {
		x, y := a.Edges[h.ww].Version, a.Edges[h.rw].Version
		reader, writer := label(a.Txns[h.rw]), label(a.Txns[(h.rw+1)%len(a.Txns)])
		s = fmt.Sprintf("Stale value written to %s(%s): %s read %s(%s) before %s changed it, and in the same statement replaced %s's version of %s(%s), so %s's change to it is lost.",
			x.Table, x.Key, reader, y.Table, y.Key, writer, writer, x.Table, x.Key, writer)
	}
	if a.Phantom {
		if p := phantomSummary(a); p != "" {
			if strings.HasPrefix(p, "Stale value") {
				s = p
			} else {
				s += " " + p
			}
		}
	}
	if a.Unexpected {
		s += " This should be impossible at the isolation level used."
	}
	return s
}
