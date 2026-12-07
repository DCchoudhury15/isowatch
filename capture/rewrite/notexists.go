package rewrite

import (
	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Inserts guarded by NOT EXISTS
//
//	INSERT INTO booking (room, day, who)
//	SELECT $1, $2, $3
//	WHERE NOT EXISTS (SELECT 1 FROM booking WHERE room = $1 AND day = $2)
//
// checks a condition and inserts a row that matches it. Two transactions
// that run this at the same time both find nothing, because neither can
// see the other's row, and both insert: a double booking. No row version
// records that either check missed the other's row, so this is a read by
// condition (see pred.go): the plan records the condition, the snapshot,
// and the rows it saw.
//
// A row is returned only when every top level condition of the WHERE
// held, so the NOT EXISTS ran and found nothing. So the hidden list holds
// no rows of the table. It holds the new row itself, when the new row
// matches the condition: the condition is evaluated again on the new row
// in RETURNING. That tells the checker which rows match the condition, so
// each transaction's check is known to have missed the other's row.
//
// Only a NOT EXISTS that is one of the top level conditions (joined by
// AND) is followed, with a subquery over one watched table whose condition
// means the same rows in every session. One under OR may not have run.

// addNotExists adds a read by condition for each NOT EXISTS that guards an
// INSERT ... SELECT, with its list and the snapshot, to the RETURNING list.
func addNotExists(p *Plan, ins *pg_query.InsertStmt, cat Catalog) {
	sel := ins.GetSelectStmt().GetSelectStmt()
	if sel == nil || len(sel.ValuesLists) > 0 || sel.WhereClause == nil ||
		(sel.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && sel.Op != pg_query.SetOperation_SETOP_NONE) {
		return
	}
	target := p.Groups[0].Table
	var preds []Pred
	var cols []*pg_query.Node
	n := p.Hidden
	for _, s := range notExists(sel.WhereClause) {
		rv, tbl, ok := existsShape(s, cat)
		if !ok || tbl.RowSecurity || !deterministic(s.WhereClause, rv, tbl, true) {
			continue
		}
		text, params, ok := condition(tbl, rv, s.WhereClause)
		if !ok {
			continue
		}
		var col *pg_query.Node
		if tbl.QualifiedName() == target.QualifiedName() {
			col, ok = newRowMatches(s.WhereClause, target, n)
		} else {
			col, ok = emptyList(n)
		}
		if !ok {
			continue
		}
		preds = append(preds, Pred{Table: tbl, Col: n, Text: text, Params: params})
		cols = append(cols, col)
		n++
	}
	if len(preds) == 0 {
		return
	}
	snap, ok := snapColumn(n)
	if !ok {
		return
	}
	ins.ReturningList = append(ins.ReturningList, cols...)
	ins.ReturningList = append(ins.ReturningList, snap)
	p.Preds = append(p.Preds, preds...)
	p.Snap = n + 1
	p.Hidden = n + 1
}

// notExists returns the subqueries of the NOT EXISTS that are top level
// conditions of where: where itself, or one of the arguments of a top
// level AND.
func notExists(where *pg_query.Node) []*pg_query.SelectStmt {
	conds := []*pg_query.Node{where}
	if b := where.GetBoolExpr(); b != nil && b.Boolop == pg_query.BoolExprType_AND_EXPR {
		conds = b.Args
	}
	var out []*pg_query.SelectStmt
	for _, c := range conds {
		b := c.GetBoolExpr()
		if b == nil || b.Boolop != pg_query.BoolExprType_NOT_EXPR || len(b.Args) != 1 {
			continue
		}
		sl := b.Args[0].GetSubLink()
		if sl == nil || sl.SubLinkType != pg_query.SubLinkType_EXISTS_SUBLINK {
			continue
		}
		if s := sl.Subselect.GetSelectStmt(); s != nil {
			out = append(out, s)
		}
	}
	return out
}

// existsShape reports whether an EXISTS subquery reads one watched table
// with a plain WHERE: no grouping, DISTINCT, set operations, WITH, locking
// or OFFSET. LIMIT is allowed when it is a constant of at least 1, which
// does not change what EXISTS finds. Its select list does not matter, and
// the WHERE is checked by deterministic.
func existsShape(s *pg_query.SelectStmt, cat Catalog) (*pg_query.RangeVar, *Table, bool) {
	switch {
	case s.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && s.Op != pg_query.SetOperation_SETOP_NONE,
		len(s.ValuesLists) > 0, s.IntoClause != nil, s.WithClause != nil,
		len(s.GroupClause) > 0, s.GroupDistinct, s.HavingClause != nil,
		len(s.DistinctClause) > 0, len(s.WindowClause) > 0, len(s.LockingClause) > 0,
		s.LimitOffset != nil, len(s.FromClause) != 1:
		return nil, nil, false
	}
	if s.LimitCount != nil {
		c := s.LimitCount.GetAConst()
		if c == nil || c.GetIval() == nil || c.GetIval().Ival < 1 {
			return nil, nil, false
		}
	}
	rv := s.FromClause[0].GetRangeVar()
	if rv == nil || aliasIsOldOrNew(rv) {
		return nil, nil, false
	}
	tbl, ok := lookup(rv, cat)
	return rv, tbl, ok
}

// newRowMatches builds the hidden column
//
//	CASE WHEN <condition on new> THEN '[[new.xmin, new.pk...]]' ELSE '[]' END
//
// The condition's columns are all of its own table (deterministic checked
// that), so each becomes the same column of the inserted row, new.column.
func newRowMatches(where *pg_query.Node, tbl *Table, n int) (*pg_query.Node, bool) {
	row := `new."xmin"::text`
	for _, pk := range tbl.PK {
		row += ", new." + quoteIdent(pk) + "::text"
	}
	tt, err := pg_query.Parse("SELECT CASE WHEN true THEN json_build_array(json_build_array(" + row +
		"))::text ELSE '[]' END AS " + hiddenName(n))
	if err != nil {
		return nil, false
	}
	target := tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0]
	if where == nil {
		return target, true // every row matches
	}
	cond := proto.Clone(where).(*pg_query.Node)
	ok := true
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if c, isCol := msg.Interface().(*pg_query.ColumnRef); isCol {
			parts, named := fieldNames(c)
			if !named || len(parts) == 0 {
				ok = false
				return
			}
			c.Fields = []*pg_query.Node{pg_query.MakeStrNode("new"), pg_query.MakeStrNode(parts[len(parts)-1])}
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
	walk(cond.ProtoReflect())
	if !ok {
		return nil, false
	}
	target.GetResTarget().Val.GetCaseExpr().Args[0].GetCaseWhen().Expr = cond
	return target, true
}

// emptyList is '[]'::text AS __isowatch_n: the check found nothing, and
// the new row is of another table.
func emptyList(n int) (*pg_query.Node, bool) {
	tt, err := pg_query.Parse("SELECT '[]'::text AS " + hiddenName(n))
	if err != nil {
		return nil, false
	}
	return tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0], true
}
