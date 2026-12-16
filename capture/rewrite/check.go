package rewrite

import (
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Check, then insert
//
//	SELECT id FROM booking WHERE room = $1 AND day = $2   -- finds nothing
//	INSERT INTO booking (room, day, who) VALUES ($1, $2, $3)
//
// Two transactions that run this at the same time both find nothing,
// because neither can see the other's row yet, and both insert: a double
// booking. The SELECT is a read by condition (see pred.go), but its
// result can be empty, so it has no row to carry the snapshot in, and no
// later read shows that the other transaction's row matches the
// condition.
//
// So the INSERT that follows carries both. When a transaction inserts
// into a table that it read by a condition earlier, the capture library
// asks WithChecks for a copy of the INSERT that also returns, for each
// such condition, the new row if the condition holds for it, and the
// snapshot. The condition's parameters are sent again as new parameters
// of the INSERT.
//
// The INSERT's snapshot is taken after the check, so it can stand for the
// check's: a transaction that it shows was still running was also running,
// or had not started, when the check ran. The opposite case (one that
// committed in between) only hides an anomaly.
//
// The condition is evaluated on the new row inside the app's own INSERT,
// so it must never fail where the check did not. Only a small grammar is
// accepted (see safeCond): comparisons, IN, BETWEEN and IS NULL of a
// column, or lower(column) and the like, with a parameter, a constant or
// another column, joined by AND, OR and NOT. No casts of columns, no
// arithmetic, no LIKE (a pattern that ends with the escape character is
// an error): those can fail on a row, and a check that found no rows never
// evaluated them.

// Check is one condition WithChecks added to an INSERT.
type Check struct {
	// Col is the index of its hidden column: a JSON list with the new
	// row's [xmin, pk...] when the condition holds for it, or [].
	Col int
	// Of is the index of the condition in the list given to WithChecks.
	Of int
}

// CheckOf returns the condition of a SELECT that reads one watched table,
// for use as a check before an insert (see above): its Text and Params as
// in Pred. It reports false for any other statement, for a condition that
// pins the whole primary key (the insert would fail on the key instead),
// and for a LIMIT that may be 0, an OFFSET, or SKIP LOCKED, after which an
// empty result does not mean that no row matches.
func CheckOf(sql string, cat Catalog) (Pred, bool) {
	tree, err := pg_query.Parse(sql)
	if err != nil || len(tree.Stmts) != 1 {
		return Pred{}, false
	}
	s := tree.Stmts[0].Stmt.GetSelectStmt()
	if s == nil {
		return Pred{}, false
	}
	rv, tbl, ok := checkShape(s, cat)
	if !ok {
		return Pred{}, false
	}
	text, params, ok := condition(tbl, rv, s.WhereClause)
	if !ok {
		return Pred{}, false
	}
	return Pred{Table: tbl, Text: text, Params: params}, true
}

// checkShape reports whether a SELECT can be a check (see CheckOf), and
// returns its table. Only the shape counts, not the values, so plans that
// share a shape agree on it.
func checkShape(s *pg_query.SelectStmt, cat Catalog) (*pg_query.RangeVar, *Table, bool) {
	switch {
	case s.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && s.Op != pg_query.SetOperation_SETOP_NONE,
		len(s.ValuesLists) > 0, s.IntoClause != nil, s.WithClause != nil,
		len(s.GroupClause) > 0, s.GroupDistinct, s.HavingClause != nil,
		len(s.DistinctClause) > 0, len(s.WindowClause) > 0,
		s.LimitOffset != nil, len(s.FromClause) != 1, s.WhereClause == nil:
		return nil, nil, false
	}
	if s.LimitCount != nil {
		c := s.LimitCount.GetAConst()
		if c == nil || c.GetIval() == nil || c.GetIval().Ival < 1 {
			return nil, nil, false
		}
	}
	for _, l := range s.LockingClause {
		if lc := l.GetLockingClause(); lc == nil || lc.WaitPolicy == pg_query.LockWaitPolicy_LockWaitSkip {
			return nil, nil, false
		}
	}
	rv := s.FromClause[0].GetRangeVar()
	if rv == nil || aliasIsOldOrNew(rv) {
		return nil, nil, false
	}
	tbl, ok := lookup(rv, cat)
	if !ok || tbl.RowSecurity || !deterministic(s.WhereClause, rv, tbl, false) || pinsKey(s.WhereClause, rv, tbl) {
		return nil, nil, false
	}
	return rv, tbl, true
}

// pinsKey reports whether the top level conditions compare every primary
// key column to a value.
func pinsKey(where *pg_query.Node, rv *pg_query.RangeVar, tbl *Table) bool {
	if len(tbl.PK) == 0 {
		return false
	}
	pinned := map[string]bool{}
	for _, c := range conjuncts(where, nil) {
		e := c.GetAExpr()
		if e == nil || e.Kind != pg_query.A_Expr_Kind_AEXPR_OP || opName(e) != "=" {
			continue
		}
		col, val := e.Lexpr.GetColumnRef(), e.Rexpr
		if col == nil {
			col, val = e.Rexpr.GetColumnRef(), e.Lexpr
		}
		if col == nil || !isValue(val) || !ownColumn(col, rv, tbl, false) {
			continue
		}
		if parts, ok := fieldNames(col); ok {
			pinned[parts[len(parts)-1]] = true
		}
	}
	for _, pk := range tbl.PK {
		if !pinned[pk] {
			return false
		}
	}
	return true
}

// WithChecks returns a copy of an INSERT plan that also returns, for each
// condition in conds, the new row when the condition holds for it, and
// the snapshot (see above). conds are Pred texts on the INSERT's table.
// The parameters of each accepted condition become new parameters of the
// INSERT, numbered from base+1 in order: the caller appends their values
// to the INSERT's own base values. A condition outside the safe grammar,
// or on another table, is left out. It reports false when none is left.
func WithChecks(p *Plan, conds []string, base int) (*Plan, bool) {
	if p.Kind != Write || !p.Insert || len(p.Groups) == 0 {
		return nil, false
	}
	tbl := p.Groups[0].Table
	tree, err := pg_query.Parse(p.SQL)
	if err != nil || len(tree.Stmts) != 1 {
		return nil, false
	}
	ins := tree.Stmts[0].Stmt.GetInsertStmt()
	if ins == nil {
		return nil, false
	}
	n, next := p.Hidden, base
	var checks []Check
	for i, text := range conds {
		where, k, ok := checkWhere(text, tbl)
		if !ok {
			continue
		}
		shiftParams(where, int32(next))
		col, ok := newRowMatches(where, tbl, n)
		if !ok {
			continue
		}
		ins.ReturningList = append(ins.ReturningList, col)
		checks = append(checks, Check{Col: n, Of: i})
		n++
		next += k
	}
	if len(checks) == 0 {
		return nil, false
	}
	out := *p
	if out.Snap == 0 {
		snap, ok := snapColumn(n)
		if !ok {
			return nil, false
		}
		ins.ReturningList = append(ins.ReturningList, snap)
		n++
		out.Snap = n
	}
	sql, err := pg_query.Deparse(tree)
	if err != nil {
		return nil, false
	}
	out.SQL, out.Hidden, out.Checks = sql, n, checks
	return &out, true
}

// checkWhere parses a Pred text, SELECT 1 FROM schema.table WHERE ..., of
// table tbl, and returns its WHERE and how many parameters it has. The
// parameters are $1 to $k, as condition numbers them.
func checkWhere(text string, tbl *Table) (*pg_query.Node, int, bool) {
	tree, err := pg_query.Parse(text)
	if err != nil || len(tree.Stmts) != 1 {
		return nil, 0, false
	}
	s := tree.Stmts[0].Stmt.GetSelectStmt()
	if s == nil || len(s.FromClause) != 1 || s.WhereClause == nil {
		return nil, 0, false
	}
	rv := s.FromClause[0].GetRangeVar()
	if rv == nil || rv.Schemaname != tbl.Schema || rv.Relname != tbl.Name || rv.Alias != nil {
		return nil, 0, false
	}
	if !safeCond(s.WhereClause) {
		return nil, 0, false
	}
	k := 0
	seen := map[int32]bool{}
	ok := true
	walkParams(s.WhereClause, func(r *pg_query.ParamRef) {
		if r.Number < 1 {
			ok = false
		}
		seen[r.Number] = true
		if int(r.Number) > k {
			k = int(r.Number)
		}
	})
	if !ok || len(seen) != k {
		return nil, 0, false // not numbered 1..k
	}
	return s.WhereClause, k, true
}

// shiftParams adds by to the number of every parameter.
func shiftParams(n *pg_query.Node, by int32) {
	walkParams(n, func(r *pg_query.ParamRef) { r.Number += by })
}

func walkParams(n *pg_query.Node, f func(*pg_query.ParamRef)) {
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if r, ok := msg.Interface().(*pg_query.ParamRef); ok {
			f(r)
			return
		}
		msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			switch {
			case fd.IsList() && fd.Message() != nil:
				l := v.List()
				for i := 0; i < l.Len(); i++ {
					walk(l.Get(i).Message())
				}
			case fd.Message() != nil && !fd.IsMap():
				walk(v.Message())
			}
			return true
		})
	}
	walk(n.ProtoReflect())
}

// compareOps are the operators a check may use. They do not fail on
// values of the right types, and with a column on one side PostgreSQL
// gives a parameter on the other side the column's type, as it did in the
// check.
var compareOps = map[string]bool{"=": true, "<>": true, "!=": true, "<": true, "<=": true, ">": true, ">=": true}

// safeFuncs never fail on a text value, and take one argument.
var safeFuncs = map[string]bool{"lower": true, "upper": true, "btrim": true, "ltrim": true, "rtrim": true,
	"length": true, "char_length": true, "character_length": true}

// safeCond reports whether a condition is in the grammar that can be
// evaluated on a new row without failing (see the top of this file).
func safeCond(n *pg_query.Node) bool {
	switch {
	case n == nil:
		return false
	case n.GetBoolExpr() != nil:
		for _, a := range n.GetBoolExpr().Args {
			if !safeCond(a) {
				return false
			}
		}
		return len(n.GetBoolExpr().Args) > 0
	case n.GetColumnRef() != nil:
		return column(n) // a boolean column
	case n.GetNullTest() != nil:
		return operand(n.GetNullTest().Arg)
	case n.GetBooleanTest() != nil:
		return column(n.GetBooleanTest().Arg)
	case n.GetAExpr() != nil:
		e := n.GetAExpr()
		op := opName(e)
		switch e.Kind {
		case pg_query.A_Expr_Kind_AEXPR_OP:
			if !compareOps[op] {
				return false
			}
			return (operand(e.Lexpr) && (value(e.Rexpr) || operand(e.Rexpr))) || (value(e.Lexpr) && operand(e.Rexpr))
		case pg_query.A_Expr_Kind_AEXPR_DISTINCT, pg_query.A_Expr_Kind_AEXPR_NOT_DISTINCT:
			return (operand(e.Lexpr) && (value(e.Rexpr) || operand(e.Rexpr))) || (value(e.Lexpr) && operand(e.Rexpr))
		case pg_query.A_Expr_Kind_AEXPR_OP_ANY, pg_query.A_Expr_Kind_AEXPR_OP_ALL:
			return compareOps[op] && operand(e.Lexpr) && arrayValue(e.Rexpr)
		case pg_query.A_Expr_Kind_AEXPR_IN:
			return (op == "=" || op == "<>") && operand(e.Lexpr) && values(e.Rexpr, 1)
		case pg_query.A_Expr_Kind_AEXPR_BETWEEN, pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN,
			pg_query.A_Expr_Kind_AEXPR_BETWEEN_SYM, pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN_SYM:
			return operand(e.Lexpr) && values(e.Rexpr, 2) && len(e.Rexpr.GetList().Items) == 2
		}
	}
	return false
}

// column reports whether n is a plain column name.
func column(n *pg_query.Node) bool {
	c := n.GetColumnRef()
	if c == nil {
		return false
	}
	_, ok := fieldNames(c)
	return ok
}

// operand is a column, or a safe function of one.
func operand(n *pg_query.Node) bool {
	if column(n) {
		return true
	}
	f := n.GetFuncCall()
	return f != nil && safeFunc(f) && operand(f.Args[0])
}

func safeFunc(f *pg_query.FuncCall) bool {
	if len(f.Args) != 1 || f.Over != nil || f.AggStar || f.AggDistinct || f.AggFilter != nil ||
		len(f.AggOrder) > 0 || f.AggWithinGroup || f.FuncVariadic {
		return false
	}
	schema, name, ok := lastName(f.Funcname)
	return ok && (schema == "" || schema == "pg_catalog") && safeFuncs[strings.ToLower(name)]
}

// value is a parameter or a constant, maybe cast, or a safe function of
// one. Their text was already read by the check, so a cast of one does
// not fail now where it did not then.
func value(n *pg_query.Node) bool {
	switch {
	case n == nil:
		return false
	case n.GetParamRef() != nil, n.GetAConst() != nil:
		return true
	case n.GetTypeCast() != nil:
		a := n.GetTypeCast().Arg
		return (a.GetParamRef() != nil || a.GetAConst() != nil) && !floatCast(n.GetTypeCast())
	case n.GetFuncCall() != nil:
		f := n.GetFuncCall()
		return safeFunc(f) && value(f.Args[0])
	}
	return false
}

// floatCast reports a cast to a floating point type. Compared with one, a
// numeric column is turned into a float, which fails for a value too big
// for it.
func floatCast(c *pg_query.TypeCast) bool {
	if c.TypeName == nil {
		return true
	}
	_, name, ok := lastName(c.TypeName.Names)
	switch strings.ToLower(name) {
	case "float4", "float8", "real", "float", "double precision":
		return true
	}
	return !ok
}

// arrayValue is the right side of = ANY (...): a parameter, maybe cast, or
// ARRAY[...] of values.
func arrayValue(n *pg_query.Node) bool {
	if a := n.GetAArrayExpr(); a != nil {
		for _, e := range a.Elements {
			if !value(e) {
				return false
			}
		}
		return len(a.Elements) > 0
	}
	if c := n.GetTypeCast(); c != nil {
		return c.Arg.GetParamRef() != nil && !floatCast(c)
	}
	return n.GetParamRef() != nil
}

// values reports whether n is a list of at least min values.
func values(n *pg_query.Node, min int) bool {
	l := n.GetList()
	if l == nil || len(l.Items) < min {
		return false
	}
	for _, it := range l.Items {
		if !value(it) {
			return false
		}
	}
	return true
}
