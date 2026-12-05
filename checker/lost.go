package checker

import (
	"github.com/DCchoudhury15/isowatch/history"
)

// lostIndex keeps the lost write count up to date without looking at every
// transaction in the window each time.
//
// Whether a version was lost depends only on the writes to its own row: the
// walks in LostWrites go from a version to the write that created it, to the
// version that write replaced, and to the read it was based on, all on the
// same row. The one way to reach another row is an update that changes the
// primary key, so rows joined by such updates are counted together, as one
// group.
//
// Each Add and each eviction marks the rows it touched as dirty. LostWrites
// recounts only the groups that have a dirty row, and keeps the count of
// every row, so the total is the sum over all rows.
//
// The index starts on the first LostWrites call. Until then Add pays
// nothing for it: many users never ask, and the collector only asks after
// the first anomaly.
type lostIndex struct {
	on bool

	rows  map[string]*rowState // row key -> writes to that row
	dirty map[string]bool      // rows to recount
	total int                  // sum of rowState.lost

	recounted int64 // rows counted again so far (for tests)
}

type rowState struct {
	// writes that replaced or created a version of this row.
	writes smallMap[*history.Write, writeRef]
	// links are rows joined to this one by updates that changed the primary
	// key, with how many such updates there are.
	links map[string]int
	// lost is how many lost versions of this row the last count found.
	lost int
}

func newLostIndex() lostIndex {
	return lostIndex{rows: map[string]*rowState{}, dirty: map[string]bool{}}
}

// writeRows returns the rows a write replaced and created a version of. A
// side is "" when the write has none (an insert or a delete).
func writeRows(src string, w *history.Write) (oldRow, newRow string) {
	if v, ok := w.Replaced(); ok {
		oldRow = rowKey(src, v.Table, v.Key)
	}
	if v, ok := w.Created(); ok {
		newRow = rowKey(src, v.Table, v.Key)
	}
	return oldRow, newRow
}

// add records the writes of a transaction that was just added to node n.
func (l *lostIndex) add(c *Checker, n *node, t *history.Txn) {
	if !l.on {
		return
	}
	for i := range t.Writes {
		w := &t.Writes[i]
		ref := writeRef{node: n.id, txn: t, write: w}
		oldRow, newRow := writeRows(t.Source, w)
		for _, r := range [2]string{oldRow, newRow} {
			if r == "" {
				continue
			}
			st := l.rows[r]
			if st == nil {
				st = &rowState{}
				l.rows[r] = st
			}
			st.writes.put(w, ref)
			l.dirty[r] = true
		}
		if oldRow != "" && newRow != "" && oldRow != newRow {
			l.link(oldRow, newRow, 1)
		}
	}
	l.touchReads(c, t)
}

// remove forgets the writes of a transaction that left the window.
func (l *lostIndex) remove(c *Checker, t *history.Txn) {
	if !l.on {
		return
	}
	for i := range t.Writes {
		w := &t.Writes[i]
		oldRow, newRow := writeRows(t.Source, w)
		if oldRow != "" && newRow != "" && oldRow != newRow {
			l.link(oldRow, newRow, -1)
		}
		for _, r := range [2]string{oldRow, newRow} {
			st := l.rows[r]
			if st == nil {
				continue
			}
			st.writes.del(w)
			if st.writes.len() == 0 {
				l.total -= st.lost
				delete(l.rows, r)
				delete(l.dirty, r)
				continue
			}
			l.dirty[r] = true
		}
	}
	l.touchReads(c, t)
}

// touchReads marks the rows a transaction read. With ByTrace, a read in one
// transaction can be what a write in another transaction of the same
// request was based on, so it changes the count of that row. Rows nobody
// wrote are skipped: they have no count.
func (l *lostIndex) touchReads(c *Checker, t *history.Txn) {
	if c.opts.GroupBy != ByTrace {
		return
	}
	for _, r := range t.Reads {
		k := rowKey(t.Source, r.Table, r.Key)
		if l.rows[k] != nil {
			l.dirty[k] = true
		}
	}
}

func (l *lostIndex) link(a, b string, d int) {
	for _, p := range [2][2]string{{a, b}, {b, a}} {
		st := l.rows[p[0]]
		if st == nil {
			continue
		}
		if st.links == nil {
			st.links = map[string]int{}
		}
		if st.links[p[1]] += d; st.links[p[1]] <= 0 {
			delete(st.links, p[1])
		}
	}
}

// group returns the row and every row joined to it by primary key changes.
func (l *lostIndex) group(row string) []string {
	if l.rows[row] == nil {
		return nil
	}
	seen := map[string]bool{row: true}
	out := []string{row}
	for i := 0; i < len(out); i++ {
		for o := range l.rows[out[i]].links {
			if !seen[o] && l.rows[o] != nil {
				seen[o] = true
				out = append(out, o)
			}
		}
	}
	return out
}

// LostWrites counts writes, among transactions still in the window, whose
// effect never reached the current state of their row.
//
// For each row we start from its newest version(s) and follow "this write
// was based on that read" back in time. Those versions survived. A version
// is lost when it is not on that path AND some later writer replaced it
// without seeing it. Blind writes (no read first) are last-writer-wins on
// purpose and are not counted.
//
// For a counter where every transaction does n = n + 1 through a read and a
// write, this equals the number of increments that went missing.
//
// Only rows changed since the last call are counted again, so calling it
// often is cheap.
func (c *Checker) LostWrites() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := &c.lost
	if !l.on {
		l.on = true
		for _, n := range c.nodes {
			for _, t := range n.txns {
				l.add(c, n, t)
			}
		}
	}
	for len(l.dirty) > 0 {
		var start string
		for r := range l.dirty {
			start = r
			break
		}
		rows := l.group(start)
		delete(l.dirty, start)
		for _, r := range rows {
			delete(l.dirty, r)
		}
		c.recount(rows)
	}
	return l.total
}

// sourced is a row version with the source it belongs to.
type sourced struct {
	src string
	v   history.Version
}

// recount counts the lost versions of a group of rows again.
func (c *Checker) recount(rows []string) {
	if len(rows) == 0 {
		return
	}
	l := &c.lost
	refs := map[*history.Write]writeRef{}
	for _, r := range rows {
		l.rows[r].writes.each(func(w *history.Write, ref writeRef) { refs[w] = ref })
	}

	// Versions some writer skipped.
	skipped := map[string]bool{}
	var starts []sourced
	for _, ref := range refs {
		n, t, w := c.nodes[ref.node], ref.txn, ref.write
		for _, v := range c.skippedRange(n, t, w) {
			skipped[vkey(t.Source, v)] = true
		}
		if created, ok := w.Created(); ok {
			if _, replaced := c.overwriter[vkey(t.Source, created)]; !replaced {
				starts = append(starts, sourced{t.Source, created})
			}
		} else if old, ok := w.Replaced(); ok {
			// A delete: what it was based on survived until it.
			if r := c.basedOn(n, t, w, old); r != nil {
				starts = append(starts, sourced{t.Source, r.Version()})
			}
		}
	}

	// Walk back from each newest version along "based on" links.
	survived := map[string]bool{}
	for _, s := range starts {
		cur := s.v
		for steps := 0; steps < 100000; steps++ {
			k := vkey(s.src, cur)
			if survived[k] {
				break
			}
			survived[k] = true
			ref, ok := c.writer[k]
			if !ok {
				break
			}
			old, ok := ref.write.Replaced()
			if !ok {
				break
			}
			r := c.basedOn(c.nodes[ref.node], ref.txn, ref.write, old)
			if r == nil {
				break // blind write: it was not based on anything
			}
			cur = r.Version()
		}
	}

	count := map[string]int{}
	for k := range skipped {
		if !survived[k] {
			count[rowOfVkey(k)]++
		}
	}
	for _, r := range rows {
		st := l.rows[r]
		l.total += count[r] - st.lost
		st.lost = count[r]
	}
	l.recounted += int64(len(rows))
}
