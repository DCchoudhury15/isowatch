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
	if where == nil {
		return true
	}
	ok := true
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
				ok = false
			}
		case *pg_query.ColumnRef:
			ok = ownColumn(m, rv, tbl, nested)
			return
		case *pg_query.TypeCast:
			ok = m.TypeName != nil && len(m.TypeName.ArrayBounds) == 0 && simpleType(m.TypeName)
			if ok && m.Arg != nil {
				walk(m.Arg.ProtoReflect())
			}
			return
		case *pg_query.FuncCall:
			ok = m.Over == nil && !m.AggStar && !m.AggDistinct && m.AggFilter == nil &&
				len(m.AggOrder) == 0 && !m.AggWithinGroup && !m.FuncVariadic && immutableFunc(m.Funcname)
		default:
			ok = false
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
			return ok
		})
	}
	walk(where.ProtoReflect())
	return ok
}

// ownColumn reports whether a column reference surely names a column of
// the condition's own table.
func ownColumn(c *pg_query.ColumnRef, rv *pg_query.RangeVar, tbl *Table, nested bool) bool {
	parts := make([]string, len(c.Fields))
	for i, f := range c.Fields {
		s := f.GetString_()
		if s == nil {
			return false // a * or something else
		}
		parts[i] = s.Sval
	}
	switch len(parts) {
	case 1:
		if !nested {
			return true // no outer query to come from
		}
		for _, col := range tbl.Columns {
			if col == parts[0] {
				return true
			}
		}
		return false
	case 2:
		return parts[0] == refName(rv)
	case 3:
		return rv.Alias == nil && parts[0] == rv.Schemaname && parts[1] == rv.Relname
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

// condition returns the Text and Params of a condition: its FROM and WHERE
// written back as SQL, with parameters numbered by first appearance.
func condition(from, where *pg_query.Node) (string, []int, bool) {
	tt, err := pg_query.Parse("SELECT 1 FROM placeholder")
	if err != nil {
		return "", nil, false
	}
	sel := tt.Stmts[0].Stmt.GetSelectStmt()
	sel.FromClause = []*pg_query.Node{proto.Clone(from).(*pg_query.Node)}
	var params []int
	if where != nil {
		w := proto.Clone(where).(*pg_query.Node)
		number := map[int32]int32{}
		var walk func(protoreflect.Message)
		walk = func(msg protoreflect.Message) {
			if p, ok := msg.Interface().(*pg_query.ParamRef); ok {
				n, seen := number[p.Number]
				if !seen {
					params = append(params, int(p.Number))
					n = int32(len(params))
					number[p.Number] = n
				}
				p.Number = n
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

// rowsColumn builds the hidden column that lists the rows a condition
// read: a subquery with copies of its FROM and WHERE.
func rowsColumn(from, where *pg_query.Node, rv *pg_query.RangeVar, tbl *Table, o Options, n int) (*pg_query.Node, bool) {
	ref := quoteIdent(refName(rv))
	cols := []string{ref + `."xmin"::text`}
	for _, pk := range tbl.PK {
		cols = append(cols, ref+"."+quoteIdent(pk)+"::text")
	}
	row := "json_build_array(" + strings.Join(cols, ", ") + ")"
	tmpl := "SELECT (SELECT coalesce(json_agg(" + row + "), '[]'::json) FROM placeholder)::text AS " + hiddenName(n)
	if o.MaxAggRows > 0 {
		tmpl = "SELECT (SELECT coalesce(json_agg(_isowatch_rows.r), '[]'::json) FROM (SELECT " + row +
			" AS r FROM placeholder LIMIT " + strconv.Itoa(o.MaxAggRows) + ") _isowatch_rows)::text AS " + hiddenName(n)
	}
	tt, err := pg_query.Parse(tmpl)
	if err != nil {
		return nil, false
	}
	target := tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0]
	sub := target.GetResTarget().Val.GetTypeCast().Arg.GetSubLink().Subselect.GetSelectStmt()
	if o.MaxAggRows > 0 {
		sub = sub.FromClause[0].GetRangeSubselect().Subquery.GetSelectStmt()
	}
	sub.FromClause = []*pg_query.Node{proto.Clone(from).(*pg_query.Node)}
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

// aggSubquery checks a scalar subquery inside an UPDATE or DELETE. It
// returns the condition when the subquery is an aggregate over one
// watched table with a condition that means the same rows in every
// session, like (SELECT count(*) FROM comment WHERE issue_id = $1).
func aggSubquery(sl *pg_query.SubLink, cat Catalog) (*pg_query.SelectStmt, *pg_query.RangeVar, *Table, bool) {
	s := sl.Subselect.GetSelectStmt()
	if s == nil {
		return nil, nil, nil, false
	}
	switch {
	case s.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && s.Op != pg_query.SetOperation_SETOP_NONE,
		len(s.ValuesLists) > 0, s.IntoClause != nil, s.WithClause != nil,
		len(s.GroupClause) > 0, s.GroupDistinct, s.HavingClause != nil,
		len(s.DistinctClause) > 0, len(s.WindowClause) > 0, len(s.LockingClause) > 0,
		s.LimitCount != nil, s.LimitOffset != nil,
		len(s.FromClause) != 1 || s.FromClause[0].GetRangeVar() == nil:
		return nil, nil, nil, false
	}
	agg := false
	for _, t := range s.TargetList {
		if hasAggregate(t) {
			agg = true
		}
	}
	if !agg {
		return nil, nil, nil, false
	}
	rv := s.FromClause[0].GetRangeVar()
	tbl, ok := lookup(rv, cat)
	if !ok || aliasIsOldOrNew(rv) || tbl.RowSecurity {
		return nil, nil, nil, false
	}
	if window, filter, vol := funcCalls(s); window || filter || vol {
		return nil, nil, nil, false
	}
	if !deterministic(s.WhereClause, rv, tbl, true) {
		return nil, nil, nil, false
	}
	return s, rv, tbl, true
}

// addConditions appends, to a write's RETURNING, the rows read by each
// aggregate subquery in its SET list or WHERE clause and the snapshot.
// start is the number of hidden columns already there.
func addConditions(p *Plan, returning *[]*pg_query.Node, exprs []*pg_query.Node, cat Catalog, o Options) {
	var preds []Pred
	var cols []*pg_query.Node
	n := p.Hidden
	for _, sl := range subLinks(exprs) {
		s, rv, tbl, ok := aggSubquery(sl, cat)
		if !ok {
			continue
		}
		text, params, ok := condition(s.FromClause[0], s.WhereClause)
		if !ok {
			continue
		}
		col, ok := rowsColumn(s.FromClause[0], s.WhereClause, rv, tbl, o, n)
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
	*returning = append(*returning, cols...)
	*returning = append(*returning, snap)
	p.Preds = preds
	p.Snap = n + 1
	p.Hidden = n + 1
}
