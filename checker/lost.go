package checker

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
// every row, so the total is the sum over all rows. The state of each row
// is kept in its rowRec.
//
// The index starts on the first LostWrites call. Until then Add pays
// nothing for it: many users never ask, and the collector only asks after
// the first anomaly.
type lostIndex struct {
	on bool

	dirty   []uint32       // rows with rowRec.dirty set (an entry may be stale)
	total   int            // sum of rowRec.lost
	byTable map[uint32]int // the same sum per table id; no zero entries

	// Scratch space for recount, kept between calls.
	epoch    uint32
	group    []uint32
	starts   []vid
	path     []vid
	skipped  map[vid]struct{}
	survived map[vid]struct{}

	recounted int64 // rows counted again so far (for tests)
}

// writeRows returns the rows a write replaced and created a version of,
// and how many of them there are: an insert or a delete has one, an update
// two (the same row twice unless the primary key changed).
func writeRows(w cwrite) (rows [2]uint32, n int) {
	if w.oldXmin != 0 {
		rows[n] = w.oldRow
		n++
	}
	if w.newXmin != 0 {
		rows[n] = w.newRow
		n++
	}
	return rows, n
}

func (l *lostIndex) markDirty(c *Checker, r uint32) {
	if rec := c.rowAt(r); !rec.dirty {
		rec.dirty = true
		l.dirty = append(l.dirty, r)
	}
}

// add records the writes of a transaction that was just added.
func (l *lostIndex) add(c *Checker, ti int32) {
	if !l.on {
		return
	}
	for i, w := range c.txnAt(ti).writes {
		ref := wref{ti, int32(i)}
		rows, cnt := writeRows(w)
		for _, r := range rows[:cnt] {
			c.rowAt(r).writes.put(ref)
			l.markDirty(c, r)
		}
		if cnt == 2 && rows[0] != rows[1] {
			l.link(c, rows[0], rows[1], 1)
		}
	}
	l.touchReads(c, ti)
}

// remove forgets the writes of a transaction that leaves the window.
func (l *lostIndex) remove(c *Checker, ti int32) {
	if !l.on {
		return
	}
	for i, w := range c.txnAt(ti).writes {
		ref := wref{ti, int32(i)}
		rows, cnt := writeRows(w)
		if cnt == 2 && rows[0] != rows[1] {
			l.link(c, rows[0], rows[1], -1)
		}
		for _, r := range rows[:cnt] {
			rec := c.rowAt(r)
			rec.writes.del(ref)
			if rec.writes.len() == 0 {
				l.addLost(rec.key.table, -int(rec.lost))
				rec.lost, rec.dirty = 0, false
				rec.links.reset()
				continue
			}
			l.markDirty(c, r)
		}
	}
	l.touchReads(c, ti)
}

// touchReads marks the rows a transaction read. With ByTrace, a read in one
// transaction can be what a write in another transaction of the same
// request was based on, so it changes the count of that row. Rows nobody
// wrote are skipped: they have no count.
func (l *lostIndex) touchReads(c *Checker, ti int32) {
	if c.opts.GroupBy != ByTrace {
		return
	}
	for _, r := range c.txnAt(ti).reads {
		if c.rowAt(r.row).writes.len() > 0 {
			l.markDirty(c, r.row)
		}
	}
}

func (l *lostIndex) link(c *Checker, a, b uint32, d int32) {
	for _, p := range [2][2]uint32{{a, b}, {b, a}} {
		links := &c.rowAt(p[0]).links
		n, _ := links.get(p[1])
		if n += d; n <= 0 {
			links.del(p[1])
		} else {
			links.put(p[1], n)
		}
	}
}

// groupOf returns the row and every row joined to it by primary key
// changes. The rows of the group carry the new epoch in rowRec.mark.
func (l *lostIndex) groupOf(c *Checker, row uint32) []uint32 {
	if c.rowAt(row).writes.len() == 0 {
		return nil
	}
	l.epoch++
	if l.epoch == 0 {
		for i := int32(1); i < c.rows.n; i++ {
			c.rows.at(i).mark = 0
		}
		l.epoch = 1
	}
	c.rowAt(row).mark = l.epoch
	out := append(l.group[:0], row)
	for i := 0; i < len(out); i++ {
		for _, o := range c.rowAt(out[i]).links.keys {
			if rec := c.rowAt(o); rec.mark != l.epoch && rec.writes.len() > 0 {
				rec.mark = l.epoch
				out = append(out, o)
			}
		}
	}
	l.group = out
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
	c.countLost()
	return c.lost.total
}

// LostWritesByTable is LostWrites split by table: schema.table to the
// number of lost writes on its rows. Tables with none are left out.
func (c *Checker) LostWritesByTable() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.countLost()
	out := make(map[string]int, len(c.lost.byTable))
	for t, n := range c.lost.byTable {
		out[c.names.list[t]] += n
	}
	return out
}

// addLost changes the lost write count of a table by d.
func (l *lostIndex) addLost(table uint32, d int) {
	if d == 0 {
		return
	}
	l.total += d
	if l.byTable == nil {
		l.byTable = map[uint32]int{}
	}
	if n := l.byTable[table] + d; n != 0 {
		l.byTable[table] = n
	} else {
		delete(l.byTable, table)
	}
}

// countLost brings the counts up to date. c.mu must be held.
func (c *Checker) countLost() {
	l := &c.lost
	if !l.on {
		l.on = true
		for ti := int32(1); ti < c.txns.n; ti++ {
			if c.txnAt(ti).t != nil {
				l.add(c, ti)
			}
		}
	}
	for len(l.dirty) > 0 {
		r := l.dirty[len(l.dirty)-1]
		l.dirty = l.dirty[:len(l.dirty)-1]
		if !c.rowAt(r).dirty {
			continue // counted with its group already
		}
		rows := l.groupOf(c, r)
		c.rowAt(r).dirty = false
		for _, x := range rows {
			c.rowAt(x).dirty = false
		}
		c.recount(rows)
	}
}

// emptyMap returns m emptied, or a new map when m grew big, because
// clearing a map costs as much as its biggest size.
func emptyMap(m map[vid]struct{}) map[vid]struct{} {
	if m == nil || len(m) > 4096 {
		return map[vid]struct{}{}
	}
	clear(m)
	return m
}

// recount counts the lost versions of a group of rows again. The rows of
// the group carry l.epoch in rowRec.mark.
func (c *Checker) recount(rows []uint32) {
	if len(rows) == 0 {
		return
	}
	l := &c.lost
	l.skipped = emptyMap(l.skipped)
	l.survived = emptyMap(l.survived)
	starts := l.starts[:0]

	// Versions some writer skipped. A write can be listed under two rows
	// of the group (a primary key change); seeing it twice changes nothing.
	for _, r := range rows {
		for _, ref := range c.rowAt(r).writes.keys {
			w := c.txnAt(ref.txn).writes[ref.w]
			l.path = c.skippedRange(ref, l.path[:0])
			for _, k := range l.path {
				l.skipped[k] = struct{}{}
			}
			if k, ok := w.created(); ok {
				if !c.replaced(k) {
					starts = append(starts, k)
				}
			} else if w.oldXmin != 0 {
				// A delete: what it was based on survived until it.
				if b := c.basedOn(ref); b.txn != 0 {
					starts = append(starts, c.readVersion(b))
				}
			}
		}
	}

	// Walk back from each newest version along "based on" links.
	for _, cur := range starts {
		for steps := 0; steps < 100000; steps++ {
			if _, ok := l.survived[cur]; ok {
				break
			}
			l.survived[cur] = struct{}{}
			ref, ok := c.writerOf(cur)
			if !ok {
				break
			}
			if c.txnAt(ref.txn).writes[ref.w].oldXmin == 0 {
				break
			}
			b := c.basedOn(ref)
			if b.txn == 0 {
				break // blind write: it was not based on anything
			}
			cur = c.readVersion(b)
		}
	}
	l.starts = starts

	for k := range l.skipped {
		if _, ok := l.survived[k]; !ok {
			if rec := c.rowAt(k.row()); rec.mark == l.epoch {
				rec.count++
			}
		}
	}
	for _, r := range rows {
		rec := c.rowAt(r)
		l.addLost(rec.key.table, int(rec.count-rec.lost))
		rec.lost, rec.count = rec.count, 0
	}
	l.recounted += int64(len(rows))
}
