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
// changing them later cannot change what the check read. Slices of plain
// values ([]byte, []int, []string...) are copied. A pointer, or another
// value that holds one (other than time.Time), is refused.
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
			rv := reflect.ValueOf(a)
			switch rv.Kind() {
			case reflect.Slice:
				// A slice of plain values, like []int for = ANY($1), is
				// copied.
				if !plainKind(rv.Type().Elem().Kind()) {
					return out, false
				}
				if rv.IsNil() {
					out = append(out, v)
					break
				}
				c := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
				reflect.Copy(c, rv)
				out = append(out, c.Interface())
			case reflect.Pointer, reflect.Map, reflect.Interface, reflect.Chan,
				reflect.Func, reflect.UnsafePointer:
				return out, false
			default:
				out = append(out, v)
			}
		}
	}
	return out, true
}

// plainKind reports a kind whose values hold no pointers.
func plainKind(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.String:
		return true
	}
	return false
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
			it := t.item(table, id, c.stmt, c.q, c.reads, c.preds)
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

// item is one condition an INSERT carries, from a read that ran as
// statement stmt (query q) when the transaction had reads and preds of
// each. A read by condition the read already recorded is reused.
func (t *Tx) item(table, id string, stmt, q, reads, preds int) checkItem {
	it := checkItem{table: table, id: id, stmt: stmt, q: q, reads: reads, preds: preds}
	for k := len(t.txn.Preds) - 1; k >= preds && k >= 0; k-- {
		if pd := &t.txn.Preds[k]; pd.Stmt == stmt && pd.Pred == id {
			it.pi = int32(k + 1)
			break
		}
	}
	return it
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
		if it.id == "" {
			continue // not known
		}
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

// For programs that send statements themselves, like the IsoWatch proxy
// (see Recorder): the same checks, in steps.

// CanCheck reports whether an INSERT later in the transaction can check a
// tracked read with this plan.
func CanCheck(p *rewrite.Plan) bool { return noteable(p) }

// CheckConds returns the conditions of a read that an INSERT into their
// table can check. original is the read's SQL as planned.
func (m *Monitor) CheckConds(original string, p *rewrite.Plan) []rewrite.Pred {
	if !noteable(p) {
		return nil
	}
	return m.checkConds(&checkRead{original: original, plan: p})
}

// CheckPlan returns an INSERT plan with conditions (Pred texts) added, to
// be sent with the values of their parameters after the base the INSERT
// has (see rewrite.WithChecks), or nil when none can be added.
func (m *Monitor) CheckPlan(p *rewrite.Plan, conds []string, base int) *rewrite.Plan {
	return m.checkPlan(p, conds, base)
}

// CheckFrom is an earlier read whose condition an INSERT carries.
type CheckFrom struct {
	Stmt Stmt         // the read, as Statement or StatementArgs returned it
	Pred rewrite.Pred // its condition
	Args [][]byte     // its values, as StatementArgs takes them; nil without parameters
}

// Checks tells the Recorder, after Statement and before Row, which earlier
// reads of this transaction an INSERT run with a CheckPlan carries:
// from[i] is the read of p.Checks[i], nil when not known.
func (r *Recorder) Checks(p *rewrite.Plan, from []*CheckFrom) {
	t := &r.t
	t.run = nil
	if len(p.Checks) == 0 || len(from) != len(p.Checks) || len(p.Groups) == 0 {
		return
	}
	table := p.Groups[0].Table.QualifiedName()
	run := &checkRun{plan: p, items: make([]checkItem, len(p.Checks))}
	for i, f := range from {
		if f == nil || f.Stmt.n >= t.stmt || f.Pred.Table == nil || f.Pred.Table.QualifiedName() != table {
			continue
		}
		args := f.Args
		id := predID(f.Pred.Text, f.Pred.Params, func(n int) ([]byte, bool) {
			if n < 1 || n > len(args) {
				return nil, false
			}
			return args[n-1], true
		})
		if id == "" {
			continue
		}
		run.items[i] = t.item(table, id, f.Stmt.n, f.Stmt.q, f.Stmt.reads, f.Stmt.preds)
	}
	t.run = run
}
