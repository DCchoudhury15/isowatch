package rewrite

import (
	"strconv"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Reads by condition
//
// A count like SELECT count(*) FROM comment WHERE issue_id = $1 reads the
// rows its condition chose. A row another transaction is inserting at the
// same moment is not among them, and no row version records that it was
// missed. So for such a read IsoWatch also records:
//
//   - which rows it saw, as a JSON list (the same hidden column every
//     tracked aggregate has), and
//   - the snapshot it ran on: pg_current_snapshot(), which gives the
//     transactions that were still running and the first xid not yet
//     started.
//
// With these the checker can prove that the read could not see a row
// another transaction wrote, once some read of the same condition lists
// that row.
//
// "The same condition" must mean the same rows in every session. So a
// condition is only used when its WHERE clause is built from columns of
// its own table, parameters, constants, operators, casts to simple types
// and functions that always give the same result for the same input. A
// column of an outer query, a subquery, now() or current_user, or a table
// with row level security turned on, make it session dependent, and the
// read is then recorded the old way only.
//
// An aggregate over two tables joined by an inner join, like Gitea's
//
//	SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id
//	WHERE issue_label.label_id = $1 AND issue.is_closed = $2
//
// is followed from one of them, the driving table (see joinAgg.driver).
// Its own conditions (label_id = $1) are a read by condition, as above, so
// a label row added at the same time is caught. The rows of the other
// table that the driving rows join to are listed as plain reads, without
// that table's own conditions (is_closed), because the count depends on
// each of them: a change that closes one of those issues changes it. Rows
// of the other table that join to nothing, and rows added to it, are not
// followed.

// Pred is one read by condition in a statement.
type Pred struct {
	Table *Table
	// Col is the index of its hidden column among the plan's hidden
	// columns: a JSON list of [xmin, pk...] for each row it read.
	Col int
	// Text is the condition: FROM and WHERE, written back as SQL with the
	// parameters numbered $1, $2... in the order they first appear. It is
	// "" when the condition may mean different rows in different sessions;
	// the rows it read are still recorded as reads.
	Text string
	// Params maps the parameters of Text to the statement's: $i in Text is
	// $Params[i-1] in the statement.
	Params []int
}

// pgCatalogFuncs are functions that always return the same result for
// the same arguments (IMMUTABLE in PostgreSQL), and are safe in a
// condition.
var immutableFuncs = map[string]bool{
	"lower": true, "upper": true, "abs": true, "length": true, "char_length": true,
	"character_length": true, "octet_length": true, "btrim": true, "ltrim": true,
	"rtrim": true, "substr": true, "substring": true, "strpos": true, "replace": true,
	"left": true, "right": true, "split_part": true, "starts_with": true, "md5": true,
	"mod": true, "floor": true, "ceil": true, "ceiling": true, "round": true, "trunc": true,
	"sign": true, "lpad": true, "rpad": true, "reverse": true, "array_length": true,
	"cardinality": true,
}

// simpleTypes are types whose text input does not depend on session
// settings. Dates and times are left out: 'now' and the time zone change
// what the same text means.
var simpleTypes = map[string]bool{
	"int2": true, "int4": true, "int8": true, "smallint": true, "integer": true, "bigint": true,
	"int": true, "text": true, "varchar": true, "bpchar": true, "char": true, "name": true,
	"bool": true, "boolean": true, "numeric": true, "decimal": true, "float4": true,
	"float8": true, "real": true, "uuid": true, "oid": true, "bytea": true,
}

// deterministic reports whether a WHERE clause chooses the same rows in
// every session: see the comment at the top of this file. rv is the one
// table in FROM. nested is true for a subquery, where a bare column name
// that the table does not have would come from the outer query.
func deterministic(where *pg_query.Node, rv *pg_query.RangeVar, tbl *Table, nested bool) bool {
	det, ok := exprCheck(where, func(c *pg_query.ColumnRef) bool { return ownColumn(c, rv, tbl, nested) })
	return det && ok
}

// exprCheck walks an expression. col is called for each column reference
// and reports whether it is allowed. det is false when something in the
// expression may mean different rows in different sessions: a function
// that is not known to be immutable, now(), a cast to a type whose input
// depends on settings. ok is false when col refused a column or the
// expression has a subquery; then nothing about it is known.
func exprCheck(where *pg_query.Node, col func(*pg_query.ColumnRef) bool) (det, ok bool) {
	if where == nil {
		return true, true
	}
	det, ok = true, true
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if !ok {
			return
		}
		switch m := msg.Interface().(type) {
		case *pg_query.Node, *pg_query.List, *pg_query.BoolExpr, *pg_query.NullTest,
			*pg_query.BooleanTest, *pg_query.A_Const, *pg_query.ParamRef, *pg_query.A_ArrayExpr,
			*pg_query.CaseExpr, *pg_query.CaseWhen, *pg_query.CoalesceExpr, *pg_query.MinMaxExpr,
			*pg_query.RowExpr, *pg_query.String, *pg_query.Integer, *pg_query.Float,
			*pg_query.Boolean, *pg_query.BitString:
		case *pg_query.A_Expr:
			switch m.Kind {
			case pg_query.A_Expr_Kind_AEXPR_OP, pg_query.A_Expr_Kind_AEXPR_OP_ANY,
				pg_query.A_Expr_Kind_AEXPR_OP_ALL, pg_query.A_Expr_Kind_AEXPR_DISTINCT,
				pg_query.A_Expr_Kind_AEXPR_NOT_DISTINCT, pg_query.A_Expr_Kind_AEXPR_NULLIF,
				pg_query.A_Expr_Kind_AEXPR_IN, pg_query.A_Expr_Kind_AEXPR_LIKE,
				pg_query.A_Expr_Kind_AEXPR_ILIKE, pg_query.A_Expr_Kind_AEXPR_BETWEEN,
				pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN, pg_query.A_Expr_Kind_AEXPR_BETWEEN_SYM,
				pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN_SYM:
			default:
				det = false
			}
		case *pg_query.ColumnRef:
			ok = col(m)
			return
		case *pg_query.TypeCast:
			if m.TypeName == nil || len(m.TypeName.ArrayBounds) > 0 || !simpleType(m.TypeName) {
				det = false
			}
		case *pg_query.TypeName:
			return // the TypeCast above checked it
		case *pg_query.FuncCall:
			if m.Over != nil || m.AggStar || m.AggDistinct || m.AggFilter != nil ||
				len(m.AggOrder) > 0 || m.AggWithinGroup || m.FuncVariadic || !immutableFunc(m.Funcname) {
				det = false
			}
		case *pg_query.SubLink, *pg_query.SelectStmt, *pg_query.RangeVar:
			ok = false // its own scope: its columns cannot be checked here
			return
		default:
			det = false // keep walking: its columns must still be known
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
			return ok
		})
	}
	walk(where.ProtoReflect())
	return det, ok
}

// ownColumn reports whether a column reference surely names a column of
// the condition's own table.
func ownColumn(c *pg_query.ColumnRef, rv *pg_query.RangeVar, tbl *Table, nested bool) bool {
	parts, ok := fieldNames(c)
	if !ok {
		return false
	}
	switch len(parts) {
	case 1:
		if !nested {
			return true // no outer query to come from
		}
		return hasColumn(tbl, parts[0])
	case 2:
		return parts[0] == refName(rv)
	case 3:
		return rv.Alias == nil && parts[0] == rv.Schemaname && parts[1] == rv.Relname
	}
	return false
}

// fieldNames returns the names of a column reference, or false for a *.
func fieldNames(c *pg_query.ColumnRef) ([]string, bool) {
	parts := make([]string, len(c.Fields))
	for i, f := range c.Fields {
		s := f.GetString_()
		if s == nil {
			return nil, false
		}
		parts[i] = s.Sval
	}
	return parts, true
}

func hasColumn(tbl *Table, name string) bool {
	for _, col := range tbl.Columns {
		if col == name {
			return true
		}
	}
	return false
}

func lastName(names []*pg_query.Node) (schema, name string, ok bool) {
	switch len(names) {
	case 1:
		if s := names[0].GetString_(); s != nil {
			return "", s.Sval, true
		}
	case 2:
		a, b := names[0].GetString_(), names[1].GetString_()
		if a != nil && b != nil {
			return a.Sval, b.Sval, true
		}
	}
	return "", "", false
}

func simpleType(t *pg_query.TypeName) bool {
	schema, name, ok := lastName(t.Names)
	return ok && (schema == "" || schema == "pg_catalog") && simpleTypes[name]
}

func immutableFunc(names []*pg_query.Node) bool {
	schema, name, ok := lastName(names)
	return ok && (schema == "" || schema == "pg_catalog") && immutableFuncs[strings.ToLower(name)]
}

// condition returns the Text and Params of a condition on table tbl,
// written as rv in the query: SELECT 1 FROM schema.table WHERE ..., with
// the table's own qualifiers taken off its columns and the parameters
// numbered by first appearance. So the same condition written with or
// without an alias, or as part of a join, has the same text.
func condition(tbl *Table, rv *pg_query.RangeVar, where *pg_query.Node) (string, []int, bool) {
	tt, err := pg_query.Parse("SELECT 1 FROM " + quoteIdent(tbl.Schema) + "." + quoteIdent(tbl.Name))
	if err != nil {
		return "", nil, false
	}
	sel := tt.Stmts[0].Stmt.GetSelectStmt()
	var params []int
	if where != nil {
		w := proto.Clone(where).(*pg_query.Node)
		number := map[int32]int32{}
		ref := refName(rv)
		var walk func(protoreflect.Message)
		walk = func(msg protoreflect.Message) {
			switch m := msg.Interface().(type) {
			case *pg_query.ParamRef:
				n, seen := number[m.Number]
				if !seen {
					params = append(params, int(m.Number))
					n = int32(len(params))
					number[m.Number] = n
				}
				m.Number = n
				return
			case *pg_query.ColumnRef:
				if parts, ok := fieldNames(m); ok {
					switch {
					case len(parts) == 2 && parts[0] == ref:
						m.Fields = m.Fields[1:]
					case len(parts) == 3 && rv.Alias == nil && parts[0] == rv.Schemaname && parts[1] == rv.Relname:
						m.Fields = m.Fields[2:]
					}
				}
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
		walk(w.ProtoReflect())
		sel.WhereClause = w
	}
	text, err := pg_query.Deparse(tt)
	if err != nil {
		return "", nil, false
	}
	return text, params, true
}

// rowsColumn builds the hidden column that lists the rows of table tbl,
// written as ref, that a query with this FROM and WHERE reads: a subquery
// with copies of them. distinct lists each row once, for a table that a
// join can reach more than once.
func rowsColumn(from []*pg_query.Node, where *pg_query.Node, ref string, tbl *Table, o Options, n int, distinct bool) (*pg_query.Node, bool) {
	q := quoteIdent(ref)
	cols := []string{q + `."xmin"::text`}
	for _, pk := range tbl.PK {
		cols = append(cols, q+"."+quoteIdent(pk)+"::text")
	}
	row := "json_build_array(" + strings.Join(cols, ", ") + ")"
	inner := distinct || o.MaxAggRows > 0
	var tmpl string
	switch {
	case !inner:
		tmpl = "SELECT (SELECT coalesce(json_agg(" + row + "), '[]'::json) FROM placeholder)::text AS " + hiddenName(n)
	case !distinct:
		// With a cap, the rows are picked in an inner query with LIMIT,
		// and only those are put in the list.
		tmpl = "SELECT (SELECT coalesce(json_agg(_isowatch_rows.r), '[]'::json) FROM (SELECT " + row +
			" AS r FROM placeholder LIMIT " + strconv.Itoa(o.MaxAggRows) + ") _isowatch_rows)::text AS " + hiddenName(n)
	default:
		// DISTINCT needs plain columns (json has no equality), so they are
		// put together after it.
		named, outer := make([]string, len(cols)), make([]string, len(cols))
		for i, c := range cols {
			named[i] = c + " AS c" + strconv.Itoa(i)
			outer[i] = "_isowatch_rows.c" + strconv.Itoa(i)
		}
		pick := "SELECT "
		if distinct {
			pick += "DISTINCT "
		}
		pick += strings.Join(named, ", ") + " FROM placeholder"
		if o.MaxAggRows > 0 {
			pick += " LIMIT " + strconv.Itoa(o.MaxAggRows)
		}
		tmpl = "SELECT (SELECT coalesce(json_agg(json_build_array(" + strings.Join(outer, ", ") + ")), '[]'::json) FROM (" +
			pick + ") _isowatch_rows)::text AS " + hiddenName(n)
	}
	tt, err := pg_query.Parse(tmpl)
	if err != nil {
		return nil, false
	}
	target := tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0]
	sub := target.GetResTarget().Val.GetTypeCast().Arg.GetSubLink().Subselect.GetSelectStmt()
	if inner {
		sub = sub.FromClause[0].GetRangeSubselect().Subquery.GetSelectStmt()
	}
	sub.FromClause = make([]*pg_query.Node, len(from))
	for i, f := range from {
		sub.FromClause[i] = proto.Clone(f).(*pg_query.Node)
	}
	if where != nil {
		sub.WhereClause = proto.Clone(where).(*pg_query.Node)
	}
	return target, true
}

// snapColumn is pg_current_snapshot()::text AS __isowatch_n. In a SELECT
// and in RETURNING it gives the snapshot the whole statement runs on, the
// same one its subqueries use.
func snapColumn(n int) (*pg_query.Node, bool) {
	tt, err := pg_query.Parse("SELECT pg_current_snapshot()::text AS " + hiddenName(n))
	if err != nil {
		return nil, false
	}
	return tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0], true
}

// subLinks returns the scalar subqueries in the given expressions, not
// looking inside subqueries.
func subLinks(nodes []*pg_query.Node) []*pg_query.SubLink {
	var out []*pg_query.SubLink
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if sl, ok := msg.Interface().(*pg_query.SubLink); ok {
			if sl.SubLinkType == pg_query.SubLinkType_EXPR_SUBLINK {
				out = append(out, sl)
			}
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
	for _, n := range nodes {
		if n != nil {
			walk(n.ProtoReflect())
		}
	}
	return out
}

// aggShape reports whether a scalar subquery is a plain aggregate: no set
// operations, grouping, DISTINCT, LIMIT, locking, window or FILTER, and
// nothing volatile.
func aggShape(s *pg_query.SelectStmt) bool {
	if s == nil {
		return false
	}
	switch {
	case s.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && s.Op != pg_query.SetOperation_SETOP_NONE,
		len(s.ValuesLists) > 0, s.IntoClause != nil, s.WithClause != nil,
		len(s.GroupClause) > 0, s.GroupDistinct, s.HavingClause != nil,
		len(s.DistinctClause) > 0, len(s.WindowClause) > 0, len(s.LockingClause) > 0,
		s.LimitCount != nil, s.LimitOffset != nil:
		return false
	}
	agg := false
	for _, t := range s.TargetList {
		if hasAggregate(t) {
			agg = true
		}
	}
	if window, filter, vol := funcCalls(s); window || filter || vol {
		return false
	}
	return agg
}

// aggReads builds the hidden columns, from number n on, that list the rows
// an aggregate SELECT reads, and their Preds: one for an aggregate over one
// table, two for a join (the driving table's, with the condition, and the
// joined rows, without). nested is true for a subquery: then a condition
// that may mean different rows in different sessions is not followed at
// all, as the rows of an outer query cannot be listed. For a whole
// SELECT, its rows are listed and only the condition is left out.
func aggReads(s *pg_query.SelectStmt, cat Catalog, o Options, n int, nested bool) ([]Pred, []*pg_query.Node, bool) {
	if len(s.FromClause) == 1 && s.FromClause[0].GetRangeVar() != nil {
		rv := s.FromClause[0].GetRangeVar()
		tbl, ok := lookup(rv, cat)
		if !ok || aliasIsOldOrNew(rv) {
			return nil, nil, false
		}
		pred := Pred{Table: tbl, Col: n}
		if !tbl.RowSecurity && deterministic(s.WhereClause, rv, tbl, nested) {
			if pred.Text, pred.Params, ok = condition(tbl, rv, s.WhereClause); !ok {
				pred.Text, pred.Params = "", nil
			}
		}
		if nested && pred.Text == "" {
			return nil, nil, false
		}
		col, ok := rowsColumn(s.FromClause, s.WhereClause, refName(rv), tbl, o, n, false)
		if !ok {
			return nil, nil, false
		}
		return []Pred{pred}, []*pg_query.Node{col}, true
	}

	j, ok := joinOf(s, cat)
	if !ok {
		return nil, nil, false
	}
	d, t := j.driver(), 0
	if d == 0 {
		t = 1
	}
	own := j.own[d]
	pred := Pred{Table: j.tbl[d], Col: n}
	if j.det[d] && !j.tbl[d].RowSecurity {
		if pred.Text, pred.Params, ok = condition(j.tbl[d], j.rv[d], and(own)); !ok {
			pred.Text, pred.Params = "", nil
		}
	}
	if nested && pred.Text == "" {
		return nil, nil, false
	}
	dFrom := []*pg_query.Node{{Node: &pg_query.Node_RangeVar{RangeVar: j.rv[d]}}}
	dcol, ok := rowsColumn(dFrom, and(own), refName(j.rv[d]), j.tbl[d], o, n, false)
	if !ok {
		return nil, nil, false
	}
	// The joined rows, without the other table's own conditions.
	both := []*pg_query.Node{dFrom[0], {Node: &pg_query.Node_RangeVar{RangeVar: j.rv[t]}}}
	tcol, ok := rowsColumn(both, and(append(append([]*pg_query.Node{}, own...), j.join...)), refName(j.rv[t]), j.tbl[t], o, n+1, true)
	if !ok {
		return nil, nil, false
	}
	return []Pred{pred, {Table: j.tbl[t], Col: n + 1}}, []*pg_query.Node{dcol, tcol}, true
}

// joinAgg is an aggregate over two watched tables joined by an inner join:
// FROM a JOIN b ON ... or FROM a, b, with its conditions split by the
// tables they use.
type joinAgg struct {
	rv   [2]*pg_query.RangeVar
	tbl  [2]*Table
	own  [2][]*pg_query.Node // conditions that use only that table
	none []*pg_query.Node    // conditions that use neither (parameters, constants)
	join []*pg_query.Node    // conditions that use both
	// det tells, for each table, whether its own conditions mean the same
	// rows in every session; detNone, the same for the ones that use
	// neither table.
	det     [2]bool
	detNone bool
}

// joinOf splits the FROM and WHERE of an aggregate over two tables. Every
// column must be known to belong to one of the two tables, and the tables
// must be joined by at least one condition.
func joinOf(s *pg_query.SelectStmt, cat Catalog) (*joinAgg, bool) {
	j := &joinAgg{det: [2]bool{true, true}, detNone: true}
	var quals []*pg_query.Node
	switch {
	case len(s.FromClause) == 2 && s.FromClause[0].GetRangeVar() != nil && s.FromClause[1].GetRangeVar() != nil:
		j.rv = [2]*pg_query.RangeVar{s.FromClause[0].GetRangeVar(), s.FromClause[1].GetRangeVar()}
	case len(s.FromClause) == 1 && s.FromClause[0].GetJoinExpr() != nil:
		je := s.FromClause[0].GetJoinExpr()
		if je.Jointype != pg_query.JoinType_JOIN_INNER || je.IsNatural || len(je.UsingClause) > 0 ||
			je.Alias != nil || je.JoinUsingAlias != nil || je.Larg.GetRangeVar() == nil || je.Rarg.GetRangeVar() == nil {
			return nil, false
		}
		j.rv = [2]*pg_query.RangeVar{je.Larg.GetRangeVar(), je.Rarg.GetRangeVar()}
		quals = conjuncts(je.Quals, nil)
	default:
		return nil, false
	}
	for i, rv := range j.rv {
		tbl, ok := lookup(rv, cat)
		if !ok || aliasIsOldOrNew(rv) {
			return nil, false
		}
		j.tbl[i] = tbl
	}
	if strings.EqualFold(refName(j.rv[0]), refName(j.rv[1])) {
		return nil, false
	}
	quals = conjuncts(s.WhereClause, quals)
	for _, c := range quals {
		var uses [2]bool
		det, ok := exprCheck(c, func(ref *pg_query.ColumnRef) bool {
			i, _, ok := j.colOf(ref)
			if ok {
				uses[i] = true
			}
			return ok
		})
		if !ok {
			return nil, false
		}
		switch {
		case uses[0] && uses[1]:
			j.join = append(j.join, c)
		case uses[0] || uses[1]:
			i := 0
			if uses[1] {
				i = 1
			}
			j.own[i] = append(j.own[i], c)
			j.det[i] = j.det[i] && det
		default:
			j.none = append(j.none, c)
			j.detNone = j.detNone && det
		}
	}
	if len(j.join) == 0 {
		return nil, false // every row with every row
	}
	return j, true
}

// colOf finds the table of a column reference and the column's name. A
// bare name must be a column of exactly one of the two tables; a name
// that neither has would come from an outer query.
func (j *joinAgg) colOf(c *pg_query.ColumnRef) (int, string, bool) {
	parts, ok := fieldNames(c)
	if !ok {
		return 0, "", false
	}
	switch len(parts) {
	case 1:
		found := -1
		for i, tbl := range j.tbl {
			if hasColumn(tbl, parts[0]) {
				if found >= 0 {
					return 0, "", false
				}
				found = i
			}
		}
		return found, parts[0], found >= 0
	case 2:
		for i, rv := range j.rv {
			if parts[0] == refName(rv) {
				return i, parts[1], true
			}
		}
	case 3:
		for i, rv := range j.rv {
			if rv.Alias == nil && rv.Schemaname != "" && parts[0] == rv.Schemaname && parts[1] == rv.Relname {
				return i, parts[2], true
			}
		}
	}
	return 0, "", false
}

// driver picks the table the join is followed from: its own conditions
// should choose few rows, as all of them are listed. It is the table whose
// own conditions pin a column to a value (label_id = $1), when only one
// does. Otherwise, when exactly one table is joined on its whole primary
// key, each row of the other finds at most one row of it, so the other
// drives (issue_label JOIN issue ON issue_label.issue_id = issue.id drives
// from issue_label). Otherwise it is the first table. The conditions that
// use neither table go with the driving table.
func (j *joinAgg) driver() int {
	d := 0
	switch a, b := j.pinned(0), j.pinned(1); {
	case a && !b:
		d = 0
	case b && !a:
		d = 1
	default:
		if j.joinedOnPK(0) && !j.joinedOnPK(1) {
			d = 1
		}
	}
	if len(j.none) > 0 {
		j.own[d] = append(j.own[d], j.none...)
		j.det[d] = j.det[d] && j.detNone
		j.none, j.detNone = nil, true
	}
	return d
}

// joinedOnPK reports whether every primary key column of table i is equal
// to a column of the other table in the join conditions.
func (j *joinAgg) joinedOnPK(i int) bool {
	for _, pk := range j.tbl[i].PK {
		found := false
		for _, c := range j.join {
			e := c.GetAExpr()
			if e == nil || e.Kind != pg_query.A_Expr_Kind_AEXPR_OP || opName(e) != "=" {
				continue
			}
			l, r := e.Lexpr.GetColumnRef(), e.Rexpr.GetColumnRef()
			if l == nil || r == nil {
				continue
			}
			li, lc, lok := j.colOf(l)
			ri, rc, rok := j.colOf(r)
			if lok && rok && li != ri && ((li == i && lc == pk) || (ri == i && rc == pk)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(j.tbl[i].PK) > 0
}

// pinned reports whether a condition of table i alone compares one of its
// columns to a value: col = $1, col = 'x' or col IN (...).
func (j *joinAgg) pinned(i int) bool {
	for _, c := range j.own[i] {
		e := c.GetAExpr()
		if e == nil {
			continue
		}
		switch {
		case e.Kind == pg_query.A_Expr_Kind_AEXPR_OP && opName(e) == "=":
			if (e.Lexpr.GetColumnRef() != nil && isValue(e.Rexpr)) || (e.Rexpr.GetColumnRef() != nil && isValue(e.Lexpr)) {
				return true
			}
		case e.Kind == pg_query.A_Expr_Kind_AEXPR_IN:
			if e.Lexpr.GetColumnRef() != nil {
				return true
			}
		}
	}
	return false
}

func isValue(n *pg_query.Node) bool {
	for n != nil && n.GetTypeCast() != nil {
		n = n.GetTypeCast().Arg
	}
	return n != nil && (n.GetParamRef() != nil || n.GetAConst() != nil)
}

func opName(e *pg_query.A_Expr) string {
	if len(e.Name) == 0 {
		return ""
	}
	if s := e.Name[len(e.Name)-1].GetString_(); s != nil {
		return s.Sval
	}
	return ""
}

// conjuncts appends the parts of an AND, flattened, to out.
func conjuncts(n *pg_query.Node, out []*pg_query.Node) []*pg_query.Node {
	if n == nil {
		return out
	}
	if b := n.GetBoolExpr(); b != nil && b.Boolop == pg_query.BoolExprType_AND_EXPR {
		for _, a := range b.Args {
			out = conjuncts(a, out)
		}
		return out
	}
	return append(out, n)
}

// and joins conditions with AND, as copies. It returns nil for none.
func and(conds []*pg_query.Node) *pg_query.Node {
	switch len(conds) {
	case 0:
		return nil
	case 1:
		return proto.Clone(conds[0]).(*pg_query.Node)
	}
	args := make([]*pg_query.Node, len(conds))
	for i, c := range conds {
		args[i] = proto.Clone(c).(*pg_query.Node)
	}
	return pg_query.MakeBoolExprNode(pg_query.BoolExprType_AND_EXPR, args, -1)
}

// addConditions appends, to a write's RETURNING, the rows read by each
// aggregate subquery in its SET list or WHERE clause and the snapshot.
// start is the number of hidden columns already there.
func addConditions(p *Plan, returning *[]*pg_query.Node, exprs []*pg_query.Node, cat Catalog, o Options) {
	var preds []Pred
	var cols []*pg_query.Node
	n := p.Hidden
	for _, sl := range subLinks(exprs) {
		s := sl.Subselect.GetSelectStmt()
		if !aggShape(s) {
			continue
		}
		ps, cs, ok := aggReads(s, cat, o, n, true)
		if !ok {
			continue
		}
		preds = append(preds, ps...)
		cols = append(cols, cs...)
		n += len(cs)
	}
	if len(preds) == 0 {
		return
	}
	snap, ok := snapColumn(n)
	if !ok {
		return
	}
	*returning = append(*returning, cols...)
	*returning = append(*returning, snap)
	p.Preds = preds
	p.Snap = n + 1
	p.Hidden = n + 1
}
