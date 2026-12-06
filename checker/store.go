package checker

import (
	"math"
	"strings"

	"github.com/DCchoudhury15/isowatch/history"
)

// This file holds the tables behind the checker. Each kind of record lives
// in a slab and is named by its position. Position 0 is never used, so a
// zero value means "none". Freed positions are reused. Records keep their
// first few entries in arrays of their own (see slab), so the usual
// transaction allocates nothing here.

// rowKey names a row: source and table numbers, and the primary key.
type rowKey struct {
	src, table uint32
	key        string
}

// rowRec is one row. refs counts how many times transactions in the
// window mention the row; the row is forgotten when it reaches zero.
type rowRec struct {
	key  rowKey
	refs int32

	// The lost write count of the row, see lost.go.
	writes listSet[wref]          // writes that replaced or created a version of the row
	links  listMap[uint32, int32] // rows joined by primary key changes, and how many
	lost   int32                  // lost versions at the last count
	count  int32                  // scratch for recount
	dirty  bool                   // in lostIndex.dirty, to be counted again
	mark   uint32                 // scratch for group
	w0     [2]wref                // first entries of writes
}

// wref names one write: a transaction position and the write's index.
type wref struct{ txn, w int32 }

// rref names one read the same way.
type rref struct{ txn, r int32 }

// cread and cwrite are the reads and writes of a transaction with row
// numbers instead of strings.
type cread struct {
	row, xmin uint32
	stmt, q   int32
}

type cwrite struct {
	oldRow, oldXmin uint32 // the version replaced (oldXmin 0 for an insert)
	newRow, newXmin uint32 // the version created (newXmin 0 for a delete)
	stmt, q         int32
}

func (w cwrite) replaced() (vid, bool) {
	if w.oldXmin == 0 {
		return 0, false
	}
	return mkvid(w.oldRow, w.oldXmin), true
}

func (w cwrite) created() (vid, bool) {
	if w.newXmin == 0 {
		return 0, false
	}
	return mkvid(w.newRow, w.newXmin), true
}

// txnRec is one transaction in the window. gen changes each time the
// position is freed, so an expiry entry for an earlier transaction at the
// same position is ignored.
type txnRec struct {
	t      *history.Txn
	reads  []cread  // in r0 when it fits
	writes []cwrite // in w0 when it fits
	node   int32
	src    uint32
	gen    uint32
	r0     [2]cread
	w0     [1]cwrite
}

// verRec is what the checker knows about one row version: who created it,
// who replaced it first, and which nodes read it. The first two readers
// are kept here; more go to a set in Checker.rsets.
type verRec struct {
	writer, over wref
	rd           [2]int32
	more         int32
}

func (v *verRec) unused() bool {
	return v.writer.txn == 0 && v.over.txn == 0 && v.rd[0] == 0 && v.rd[1] == 0 && v.more == 0
}

// nodeRec is one node of the graph: a transaction, or with ByTrace every
// transaction of one request.
type nodeRec struct {
	id   string
	txns []int32
	xids map[xidKey]int32        // xids of all transactions, only once there are two or more
	out  listMap[int32, edgeSet] // to -> edges
	in   listSet[int32]
	vers []vid // versions this node is indexed under; may repeat
	last int64 // newest commit, see stamp
	mark uint32
	prev int32

	// First entries of the slices above.
	t0   [1]int32
	v0   [3]vid
	outK [2]int32
	outV [2]edgeSet
	inK  [2]int32
}

// inline points empty slices at the node's own arrays.
func (n *nodeRec) inline() {
	if n.txns == nil {
		n.txns = n.t0[:0]
	}
	if n.vers == nil {
		n.vers = n.v0[:0]
	}
	if n.out.keys == nil {
		n.out.keys, n.out.vals = n.outK[:0], n.outV[:0]
	}
	if n.in.keys == nil {
		n.in.keys = n.inK[:0]
	}
}

// xidKey is a transaction id on one source. Two clusters can use the same
// xid for different transactions.
type xidKey struct{ src, xid uint32 }

// expiring is one transaction waiting to leave the window.
type expiring struct {
	txn int32
	gen uint32
}

// row returns the number of a row, adding it if needed, and counts one
// more mention of it.
func (c *Checker) row(src uint32, table, key string) uint32 {
	tid := c.lastTableID
	if !c.haveTable || table != c.lastTable {
		tid = c.names.id(table)
		// The kept copy, not table: that may be a slice of a big string.
		c.lastTable, c.lastTableID, c.haveTable = c.names.list[tid], tid, true
	}
	k := rowKey{src: src, table: tid, key: key}
	if r, ok := c.rowIDs[k]; ok {
		c.rowAt(r).refs++
		return r
	}
	r := uint32(c.rows.alloc())
	rec := c.rowAt(r)
	if c.opts.Compact {
		k.key = strings.Clone(k.key) // not a slice of the transaction's history
	}
	rec.key, rec.refs = k, 1
	if rec.writes.keys == nil {
		rec.writes.keys = rec.w0[:0]
	}
	c.rowIDs[k] = r
	return r
}

func (c *Checker) rowAt(r uint32) *rowRec   { return c.rows.at(int32(r)) }
func (c *Checker) txnAt(ti int32) *txnRec   { return c.txns.at(ti) }
func (c *Checker) nodeAt(ni int32) *nodeRec { return c.nodes.at(ni) }
func (c *Checker) verAt(vi int32) *verRec   { return c.vslab.at(vi) }

// unref drops one mention of a row, and forgets the row at zero.
func (c *Checker) unref(r uint32) {
	if r == 0 {
		return
	}
	rec := c.rowAt(r)
	if rec.refs--; rec.refs > 0 {
		return
	}
	delete(c.rowIDs, rec.key)
	rec.writes.reset()
	rec.links.reset()
	rec.key, rec.lost, rec.count, rec.dirty, rec.mark = rowKey{}, 0, 0, false, 0
	c.rows.release(int32(r))
}

// version returns a version with its table and key.
func (c *Checker) version(k vid) history.Version {
	rk := c.rowAt(k.row()).key
	return history.Version{Table: c.names.list[rk.table], Key: rk.key, Xmin: k.xmin()}
}

// newTxn stores a transaction of node n and returns its position.
func (c *Checker) newTxn(t *history.Txn, n int32) int32 {
	ti := c.txns.alloc()
	tr := c.txnAt(ti)
	tr.t, tr.node = t, n
	tr.src = c.names.id(t.Source)
	if tr.reads == nil {
		tr.reads, tr.writes = tr.r0[:0], tr.w0[:0]
	}
	tr.reads = grow(tr.reads, len(t.Reads))
	for i, r := range t.Reads {
		tr.reads[i] = cread{row: c.row(tr.src, r.Table, r.Key), xmin: r.Xmin, stmt: int32(r.Stmt), q: int32(r.Q)}
	}
	tr.writes = grow(tr.writes, len(t.Writes))
	for i, w := range t.Writes {
		cw := cwrite{oldXmin: w.OldXmin, newXmin: w.NewXmin, stmt: int32(w.Stmt), q: int32(w.Q)}
		if w.OldXmin != 0 {
			cw.oldRow = c.row(tr.src, w.Table, w.OldKey)
		}
		if w.NewXmin != 0 {
			cw.newRow = c.row(tr.src, w.Table, w.NewKey)
		}
		tr.writes[i] = cw
	}
	if len(t.Preds) > 0 {
		preds := make([]cpred, len(t.Preds))
		for i, p := range t.Preds {
			preds[i] = cpred{pred: c.predFor(tr.src, p.Pred), stmt: int32(p.Stmt), q: int32(p.Q), snap: parseSnapshot(p.Snap)}
		}
		for i, r := range t.Reads {
			if r.P > 0 && int(r.P) <= len(preds) {
				cp := &preds[r.P-1]
				cp.vids = append(cp.vids, mkvid(tr.reads[i].row, r.Xmin))
			}
		}
		for i, p := range t.Preds {
			cp := &preds[i]
			cp.nread = len(cp.vids)
			for _, o := range p.Own {
				cp.vids = append(cp.vids, mkvid(c.row(tr.src, o.Table, o.Key), o.Xmin))
			}
		}
		c.tpreds[ti] = preds
	}
	return ti
}

// grow returns s with length n, reusing its memory when it is big enough.
func grow[T any](s []T, n int) []T {
	if cap(s) >= n {
		return s[:n]
	}
	return make([]T, n)
}

// freeTxn forgets a transaction. Nothing may point to it any more.
func (c *Checker) freeTxn(ti int32) {
	tr := c.txnAt(ti)
	for _, r := range tr.reads {
		c.unref(r.row)
	}
	for _, w := range tr.writes {
		c.unref(w.oldRow)
		c.unref(w.newRow)
	}
	if len(c.tpreds) == 0 {
		// nothing to do: the usual case
	} else if preds, ok := c.tpreds[ti]; ok {
		for _, cp := range preds {
			for _, k := range cp.vids[cp.nread:] {
				c.unref(k.row())
			}
		}
		delete(c.tpreds, ti)
	}
	// Keep small heap slices for the next transaction here, but never a
	// big one, and point back at the arrays otherwise.
	reads, writes := tr.reads[:0], tr.writes[:0]
	if cap(reads) > 16 {
		reads = nil
	}
	if cap(writes) > 16 {
		writes = nil
	}
	gen := tr.gen + 1
	*tr = txnRec{gen: gen}
	if reads != nil && cap(reads) > len(tr.r0) {
		tr.reads = reads
	} else {
		tr.reads = tr.r0[:0]
	}
	if writes != nil && cap(writes) > len(tr.w0) {
		tr.writes = writes
	} else {
		tr.writes = tr.w0[:0]
	}
	c.txns.release(ti)
}

// nodeOf returns the node of the transaction that made a write, or 0.
func (c *Checker) nodeOf(w wref) int32 {
	if w.txn == 0 {
		return 0
	}
	return c.txnAt(w.txn).node
}

// newNode adds an empty node.
func (c *Checker) newNode(id string) int32 {
	ni := c.nodes.alloc()
	n := c.nodeAt(ni)
	n.id, n.last = id, math.MinInt64
	n.inline()
	c.nodeIDs[id] = ni
	return ni
}

// freeNode forgets a node, keeping small slices for the next one.
func (c *Checker) freeNode(ni int32) {
	n := c.nodeAt(ni)
	delete(c.nodeIDs, n.id)
	n.out.reset()
	n.in.reset()
	out, in := n.out, n.in
	*n = nodeRec{}
	// Edge lists that outgrew the node's arrays keep their heap memory for
	// the next node here. Everything else starts again on the node's own
	// arrays (see inline).
	if cap(out.keys) > len(n.outK) {
		n.out = out
	}
	if cap(in.keys) > len(n.inK) {
		n.in = in
	}
	c.nodes.release(ni)
}

// node returns the node with the given id, or nil.
func (c *Checker) node(id string) *nodeRec {
	if ni, ok := c.nodeIDs[id]; ok {
		return c.nodeAt(ni)
	}
	return nil
}

// ver returns the position of a version's record, adding it if needed.
func (c *Checker) ver(k vid) int32 {
	if vi, ok := c.vers[k]; ok {
		return vi
	}
	vi := c.vslab.alloc()
	c.vers[k] = vi
	return vi
}

// dropVerIfUnused forgets a version's record when nothing refers to it.
func (c *Checker) dropVerIfUnused(k vid, vi int32) {
	if !c.verAt(vi).unused() {
		return
	}
	delete(c.vers, k)
	*c.verAt(vi) = verRec{}
	c.vslab.release(vi)
}

// writerOf returns who created a version, if that is known.
func (c *Checker) writerOf(k vid) (wref, bool) {
	if vi, ok := c.vers[k]; ok && c.verAt(vi).writer.txn != 0 {
		return c.verAt(vi).writer, true
	}
	return wref{}, false
}

// replaced reports whether someone replaced a version.
func (c *Checker) replaced(k vid) bool {
	vi, ok := c.vers[k]
	return ok && c.verAt(vi).over.txn != 0
}

// hasReader reports whether node n read version vi.
func (c *Checker) hasReader(vi, n int32) bool {
	v := c.verAt(vi)
	if v.rd[0] == n || v.rd[1] == n {
		return true
	}
	return v.more != 0 && c.rsets.at(v.more).has(n)
}

func (c *Checker) addReader(vi, n int32) {
	v := c.verAt(vi)
	switch {
	case v.rd[0] == 0:
		v.rd[0] = n
	case v.rd[1] == 0:
		v.rd[1] = n
	default:
		if v.more == 0 {
			v.more = c.rsets.alloc()
		}
		c.rsets.at(v.more).put(n)
	}
}

func (c *Checker) delReader(vi, n int32) {
	v := c.verAt(vi)
	switch {
	case v.rd[0] == n:
		v.rd[0] = 0
	case v.rd[1] == n:
		v.rd[1] = 0
	case v.more != 0:
		s := c.rsets.at(v.more)
		s.del(n)
		if s.len() == 0 {
			s.reset()
			c.rsets.release(v.more)
			v.more = 0
		}
	}
}

// readers calls f for every node that read version vi. f must not change
// the readers of vi.
func (c *Checker) readers(vi int32, f func(n int32)) {
	v := c.verAt(vi)
	for _, n := range v.rd {
		if n != 0 {
			f(n)
		}
	}
	if v.more != 0 {
		for _, n := range c.rsets.at(v.more).keys {
			f(n)
		}
	}
}

// owns reports whether any transaction in node n wrote the given xmin on
// the given source.
func (c *Checker) owns(ni int32, src, xmin uint32) bool {
	n := c.nodeAt(ni)
	if n.xids != nil {
		return n.xids[xidKey{src, xmin}] > 0
	}
	for _, ti := range n.txns {
		if tr := c.txnAt(ti); tr.src == src && tr.t.Owns(xmin) {
			return true
		}
	}
	return false
}

func (c *Checker) addXids(ni, ti int32, d int32) {
	n := c.nodeAt(ni)
	tr := c.txnAt(ti)
	for _, x := range tr.t.Xids {
		k := xidKey{tr.src, x}
		if n.xids[k] += d; n.xids[k] <= 0 {
			delete(n.xids, k)
		}
	}
}
