package capture

import (
	"database/sql/driver"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
	"github.com/DCchoudhury15/isowatch/history"
)

// Check, then insert (see rewrite/check.go)
//
// A transaction keeps its last few reads of one table: plain SELECTs and
// aggregates. When it then inserts into a table, the INSERT is sent with
// the conditions of those reads of the same table added (rewrite.
// WithChecks). For each new row that matches one, the read is recorded as
// a read by condition: with the condition's name, the INSERT's snapshot
// (or the aggregate's own, which it already had), and the new row as a
// row of its own that matches. The checker then sees that two such
// transactions each missed the other's row.

// maxChecks is how many earlier reads one transaction remembers, and so
// how many conditions an INSERT may carry.
const maxChecks = 8

// checkRead is a read that may be the check of a later INSERT.
type checkRead struct {
	original string
	plan     *rewrite.Plan
	args     []any // values of $1, $2..., copied (see keepArgs)
	stmt, q  int
	reads    int // len(txn.Reads) when it ran
	preds    int // len(txn.Preds) when it ran
}

// checkItem is one condition an INSERT carries.
type checkItem struct {
	table   string
	id      string
	stmt, q int
	reads   int
	preds   int
	pi      int32 // 1 + its index in txn.Preds, or 0 before the first match
}

// checkRun is the INSERT being run with conditions: its plan, and one
// item for each of the plan's Checks.
type checkRun struct {
	plan  *rewrite.Plan
	items []checkItem
}

// noteable reports whether an INSERT may check a read with this plan: a
// SELECT of one table that can be a check, or an aggregate with a
// condition.
func noteable(p *rewrite.Plan) bool {
	return (p.Kind == rewrite.Read && p.MayCheck) || (p.Kind == rewrite.AggRead && p.Snap > 0)
}

// noteRead remembers a tracked read that an INSERT may follow (see
// noteable). args are the values of $1, $2... A read whose values could
// change before the INSERT is not kept.
func (t *Tx) noteRead(original string, p *rewrite.Plan, args []any, stmt, q int) {
	if !noteable(p) {
		return
	}
	var c *checkRead
	if len(t.checks) < maxChecks {
		t.checks = append(t.checks, checkRead{})
		c = &t.checks[len(t.checks)-1]
	} else {
		c = &t.checks[t.nchecks%maxChecks]
	}
	kept, ok := keepArgs(c.args[:0], args)
	if !ok {
		// Forget it, and the slot holds nothing that an INSERT checks.
		*c = checkRead{args: kept[:0]}
		t.nchecks++
		return
	}
	*c = checkRead{original: original, plan: p, args: kept, stmt: stmt, q: q,
		reads: len(t.txn.Reads), preds: len(t.txn.Preds)}
	t.nchecks++
}

// keepArgs appends copies of argument values to out, so that the app
// changing them later cannot change what the check read. A pointer or a
// value that holds one (other than []byte, which is copied, and
// time.Time) is refused.
func keepArgs(out, args []any) ([]any, bool) {
	for _, a := range args {
		switch v := a.(type) {
		case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64, time.Time:
			out = append(out, v)
		case []byte:
			if v != nil {
				v = append([]byte{}, v...)
			}
			out = append(out, v)
		default:
			switch reflect.TypeOf(a).Kind() {
			case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface, reflect.Chan,
				reflect.Func, reflect.UnsafePointer:
				return out, false
			}
			out = append(out, v)
		}
	}
	return out, true
}

// sqlArgs returns the values of database/sql parameters by position, or
// false when one is named.
func sqlArgs(args []driver.NamedValue) ([]any, bool) {
	out := make([]any, len(args))
	for _, a := range args {
		if a.Name != "" || a.Ordinal < 1 || a.Ordinal > len(args) {
			return nil, false
		}
		out[a.Ordinal-1] = a.Value
	}
	return out, true
}

// checksFor returns the plan to run an INSERT with, and the values of the
// parameters it adds after the nargs the app passed. Without earlier reads
// of the table it returns p and nil.
func (t *Tx) checksFor(p *rewrite.Plan, nargs int) (*rewrite.Plan, []any) {
	t.run = nil
	if t.nchecks == 0 || p.Kind != rewrite.Write || !p.Insert || len(p.Groups) == 0 {
		return p, nil
	}
	table := p.Groups[0].Table.QualifiedName()
	var conds []string
	var items []checkItem
	var vals [][]any
	first := max(0, t.nchecks-maxChecks)
	for i := first; i < t.nchecks; i++ {
		c := &t.checks[i%maxChecks]
		if c.plan == nil {
			continue
		}
		for _, pr := range t.m.checkConds(c) {
			if pr.Table.QualifiedName() != table {
				continue
			}
			arg := goArgs(c.args)
			id := predID(pr.Text, pr.Params, arg)
			if id == "" {
				continue
			}
			dup := false
			for _, it := range items {
				dup = dup || (it.id == id && it.stmt == c.stmt)
			}
			if dup {
				continue
			}
			v := make([]any, len(pr.Params))
			for j, n := range pr.Params {
				v[j] = c.args[n-1] // predID checked that n is in range
			}
			it := checkItem{table: table, id: id, stmt: c.stmt, q: c.q, reads: c.reads, preds: c.preds}
			for k := len(t.txn.Preds) - 1; k >= c.preds; k-- {
				if pd := &t.txn.Preds[k]; pd.Stmt == c.stmt && pd.Pred == id {
					it.pi = int32(k + 1)
					break
				}
			}
			conds, items, vals = append(conds, pr.Text), append(items, it), append(vals, v)
		}
	}
	if len(conds) == 0 {
		return p, nil
	}
	cp := t.m.checkPlan(p, conds, nargs)
	if cp == nil {
		return p, nil
	}
	run := &checkRun{plan: cp, items: make([]checkItem, len(cp.Checks))}
	var extra []any
	for i, c := range cp.Checks {
		run.items[i] = items[c.Of]
		extra = append(extra, vals[c.Of]...)
	}
	t.run = run
	return cp, extra
}

// recordChecks records, for one row an INSERT with checks returned, the
// conditions its new row matches.
func (t *Tx) recordChecks(p *rewrite.Plan, hidden [][]byte) {
	if t.run == nil || t.run.plan != p {
		return
	}
	var snap string
	if p.Snap > 0 && p.Snap <= len(hidden) && hidden[p.Snap-1] != nil {
		snap = string(hidden[p.Snap-1])
	}
	for i, c := range p.Checks {
		it := &t.run.items[i]
		if c.Col >= len(hidden) || hidden[c.Col] == nil || !t.rl.parse(hidden[c.Col]) || t.rl.rows() == 0 {
			continue
		}
		if it.pi == 0 {
			if snap == "" {
				continue
			}
			t.txn.Preds = append(t.txn.Preds, history.PredRead{Stmt: it.stmt, Q: it.q, Table: it.table, Pred: it.id, Snap: snap})
			it.pi = int32(len(t.txn.Preds))
			// The rows the check returned are the rows it read by
			// this condition.
			for k := it.reads; k < len(t.txn.Reads); k++ {
				if r := &t.txn.Reads[k]; r.Stmt == it.stmt && r.P == 0 && r.Table == it.table {
					r.P = it.pi
				}
			}
		}
		pd := &t.txn.Preds[it.pi-1]
		for ri := 0; ri < t.rl.rows(); ri++ {
			vals := t.rl.row(ri)
			if len(vals) != 1+len(p.Groups[0].Table.PK) {
				continue
			}
			x, key, ok := t.decode(vals)
			if !ok || !t.txn.Owns(x) {
				continue
			}
			pd.Own = append(pd.Own, history.Version{Table: it.table, Key: key, Xmin: x})
		}
	}
}

// checkConds returns the conditions of an earlier read that an INSERT can
// check: an aggregate's own, or the WHERE of a SELECT of one table.
func (m *Monitor) checkConds(c *checkRead) []rewrite.Pred {
	if c.plan.Kind == rewrite.AggRead {
		return c.plan.Preds
	}
	return m.checkOfs.get(c.original, func() []rewrite.Pred {
		if pr, ok := rewrite.CheckOf(c.original, m); ok {
			return []rewrite.Pred{pr}
		}
		return nil
	})
}

// checkPlan returns the INSERT plan with the given conditions added, or
// nil when none can be.
func (m *Monitor) checkPlan(p *rewrite.Plan, conds []string, base int) *rewrite.Plan {
	key := strconv.Itoa(base) + "\x00" + p.SQL + "\x00" + strings.Join(conds, "\x00")
	return m.checkPlans.get(key, func() *rewrite.Plan {
		cp, ok := rewrite.WithChecks(p, conds, base)
		if !ok {
			return nil
		}
		return cp
	})
}

// smallCache keeps about size to 2*size values, like rewrite.Cache.
type smallCache[V any] struct {
	mu       sync.Mutex
	size     int
	cur, old map[string]V
}

func (c *smallCache[V]) get(key string, make func() V) V {
	c.mu.Lock()
	if v, ok := c.cur[key]; ok {
		c.mu.Unlock()
		return v
	}
	if v, ok := c.old[key]; ok {
		c.put(key, v)
		c.mu.Unlock()
		return v
	}
	c.mu.Unlock()
	v := make()
	c.mu.Lock()
	c.put(key, v)
	c.mu.Unlock()
	return v
}

func (c *smallCache[V]) put(key string, v V) {
	if c.cur == nil || len(c.cur) >= c.size {
		c.old, c.cur = c.cur, make(map[string]V)
	}
	c.cur[key] = v
}
