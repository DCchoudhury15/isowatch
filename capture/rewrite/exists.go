package rewrite

import (
	pg_query "github.com/pganalyze/pg_query_go/v6"
)

// SELECT EXISTS
//
//	SELECT EXISTS (SELECT 1 FROM users WHERE email = $1)
//
// is a common way to check before an insert. It always returns one row,
// so like an aggregate it can carry the rows it read and the snapshot: a
// read by condition (see pred.go). The list holds at most one row, the
// way EXISTS stops at the first one; listing fewer rows than match can
// only hide an anomaly. With the snapshot, an INSERT that follows can
// show that the check missed another transaction's row (see check.go).
//
// Only a SELECT without FROM whose every output is EXISTS (...) or NOT
// EXISTS (...) over one watched table, as existsShape allows, is planned
// this way.

// maxExists is how many EXISTS one SELECT may have.
const maxExists = 4

// planExists plans a SELECT whose outputs are all EXISTS checks. It
// reports false for any other statement.
func planExists(s *pg_query.SelectStmt, cat Catalog) (*Plan, bool) {
	if len(s.FromClause) != 0 || s.WhereClause != nil || len(s.TargetList) == 0 || len(s.TargetList) > maxExists ||
		len(s.SortClause) > 0 || s.LimitCount != nil || s.LimitOffset != nil || len(s.LockingClause) > 0 ||
		len(s.GroupClause) > 0 || s.HavingClause != nil || len(s.DistinctClause) > 0 || len(s.WindowClause) > 0 {
		return nil, false
	}
	var subs []*pg_query.SelectStmt
	for _, t := range s.TargetList {
		rt := t.GetResTarget()
		if rt == nil {
			return nil, false
		}
		v := rt.Val
		if b := v.GetBoolExpr(); b != nil && b.Boolop == pg_query.BoolExprType_NOT_EXPR && len(b.Args) == 1 {
			v = b.Args[0]
		}
		sl := v.GetSubLink()
		if sl == nil || sl.SubLinkType != pg_query.SubLinkType_EXISTS_SUBLINK || sl.Subselect.GetSelectStmt() == nil {
			return nil, false
		}
		subs = append(subs, sl.Subselect.GetSelectStmt())
	}
	p := &Plan{Kind: AggRead}
	var cols []*pg_query.Node
	for _, sub := range subs {
		rv, tbl, ok := existsShape(sub, cat)
		if !ok {
			return nil, false
		}
		pred := Pred{Table: tbl, Col: len(cols)}
		if !tbl.RowSecurity && deterministic(sub.WhereClause, rv, tbl, true) {
			if text, params, ok := condition(tbl, rv, sub.WhereClause); ok {
				pred.Text, pred.Params = text, params
			}
		}
		col, ok := rowsColumn(sub.FromClause, sub.WhereClause, refName(rv), tbl, Options{MaxAggRows: 1}, len(cols), false)
		if !ok {
			return nil, false
		}
		cols = append(cols, col)
		p.Preds = append(p.Preds, pred)
		p.Groups = append(p.Groups, Group{Table: tbl})
	}
	s.TargetList = append(s.TargetList, cols...)
	p.Hidden = len(cols)
	for _, pr := range p.Preds {
		if pr.Text == "" {
			continue
		}
		snap, ok := snapColumn(len(cols))
		if !ok {
			for i := range p.Preds {
				p.Preds[i].Text, p.Preds[i].Params = "", nil
			}
			break
		}
		s.TargetList = append(s.TargetList, snap)
		p.Snap, p.Hidden = len(cols)+1, len(cols)+1
		break
	}
	return p, true
}
