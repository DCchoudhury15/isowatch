package rewrite

import (
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Lists of rows
//
// Some statements cannot carry a row's version in each row they return: a
// SELECT with GROUP BY returns groups, not rows, and a data-modifying
// statement inside WITH returns its rows to the main query, not to the
// app. For these, one hidden column holds a JSON list of rows:
//
//   - the rows a SELECT with GROUP BY or HAVING read, from a copy of its
//     FROM and WHERE, as aggregates do (see pred.go). Without LIMIT, such a
//     query reads every row of its FROM and WHERE, so the copy lists
//     exactly those rows. With LIMIT it may stop early, so it is not
//     tracked;
//   - the rows written by INSERT, UPDATE or DELETE inside WITH: the
//     statement gets the usual hidden RETURNING columns, and the main query
//     lists them with (SELECT json_agg(...) FROM the_cte). PostgreSQL always
//     runs such a statement to the end, whether or not the main query reads
//     its rows.
//
// The reads inside a WITH query that only reads (WITH x AS (SELECT ...))
// are not listed. PostgreSQL can push the main query's conditions into it
// and read fewer rows than a copy would list, and a read that did not
// happen could invent an anomaly.
//
// A list is the same for every row of the result, so when the result can
// have many rows it is sent in the first one only:
//
//	CASE WHEN row_number() OVER () = 1 THEN (SELECT json_agg(...) ...)::text END
//
// PostgreSQL runs the subquery once, when the first row needs it.

// WriteList is a hidden column that lists rows written inside WITH: a JSON
// array of [old xmin, old pk..., new xmin, new pk...] for each row, with
// NULL for a side that does not exist (old for an insert, new for a
// delete).
type WriteList struct {
	Table *Table
	Col   int
}

// shadowed hides the tables whose bare name is also the name of a WITH
// query of the statement: in WITH lists AS (...) SELECT ... FROM lists,
// lists is the WITH query, not the table.
type shadowed struct {
	cat   Catalog
	names map[string]bool
}

func (s shadowed) Lookup(schema, name string) (*Table, bool) {
	if schema == "" && s.names[name] {
		return nil, false
	}
	return s.cat.Lookup(schema, name)
}

// shadow returns cat with the names of the WITH queries hidden.
func shadow(cat Catalog, w *pg_query.WithClause) Catalog {
	names := map[string]bool{}
	for _, c := range w.Ctes {
		if cte := c.GetCommonTableExpr(); cte != nil {
			names[cte.Ctename] = true
		}
	}
	return shadowed{cat, names}
}

// lists collects hidden list columns, numbered from n.
type lists struct {
	n      int
	preds  []Pred
	writes []WriteList
	cols   []*pg_query.Node
}

func (l *lists) addReads(ps []Pred, cs []*pg_query.Node) {
	l.preds = append(l.preds, ps...)
	l.cols = append(l.cols, cs...)
	l.n += len(cs)
}

// finish appends the list columns, and the snapshot if a list has a
// condition and the plan has no snapshot yet, to targets. With once, each
// column is only filled in the first row (see the top of this file).
func (l *lists) finish(p *Plan, targets *[]*pg_query.Node, once bool) bool {
	if len(l.cols) == 0 {
		return false
	}
	cols := l.cols
	if p.Snap == 0 {
		for _, pr := range l.preds {
			if pr.Text == "" {
				continue
			}
			snap, ok := snapColumn(l.n)
			if !ok {
				return false
			}
			cols = append(cols, snap)
			p.Snap = l.n + 1
			l.n++
			break
		}
	}
	if once {
		for _, c := range cols {
			if !firstRowOnly(c) {
				return false
			}
		}
	}
	*targets = append(*targets, cols...)
	p.Preds = append(p.Preds, l.preds...)
	p.WriteLists = append(p.WriteLists, l.writes...)
	p.Hidden = l.n
	return true
}

// firstRowOnly changes a hidden column "expr AS name" into
// "CASE WHEN row_number() OVER () = 1 THEN expr END AS name".
func firstRowOnly(col *pg_query.Node) bool {
	rt := col.GetResTarget()
	if rt == nil {
		return false
	}
	tt, err := pg_query.Parse("SELECT CASE WHEN row_number() OVER () = 1 THEN NULL END")
	if err != nil {
		return false
	}
	c := tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0].GetResTarget().Val
	c.GetCaseExpr().Args[0].GetCaseWhen().Result = rt.Val
	rt.Val = c
	return true
}

// readLists builds the hidden columns that list the rows a SELECT reads,
// from number n on, by running a copy of its FROM and WHERE. Over one
// table, or two joined by an inner join, the lists are reads by condition
// when the conditions allow (see aggReads). Otherwise there is one list,
// without a condition, for each watched table directly in FROM, including
// the tables of outer joins (a row missing from the nullable side lists as
// NULL and is skipped).
func readLists(s *pg_query.SelectStmt, cat Catalog, o Options, n int) ([]Pred, []*pg_query.Node, bool) {
	if s.LimitCount != nil || s.LimitOffset != nil || len(s.LockingClause) > 0 ||
		(s.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && s.Op != pg_query.SetOperation_SETOP_NONE) ||
		len(s.ValuesLists) > 0 || s.IntoClause != nil || s.WithClause != nil || len(s.FromClause) == 0 {
		return nil, nil, false
	}
	if _, _, vol := funcCalls(s); vol {
		return nil, nil, false
	}
	if ps, cs, ok := aggReads(s, cat, o, n, false); ok {
		return ps, cs, true
	}
	return tableLists(s, cat, o, n)
}

// tableLists builds one list, without a condition, for each watched table
// directly in the FROM of s: the rows of that table its FROM and WHERE
// give, each once.
func tableLists(s *pg_query.SelectStmt, cat Catalog, o Options, n int) ([]Pred, []*pg_query.Node, bool) {
	var rvs []*pg_query.RangeVar
	collectTables(s.FromClause, cat, &rvs)
	if len(rvs) == 0 {
		return nil, nil, false
	}
	names := map[string]bool{}
	for _, rv := range rvs {
		k := strings.ToLower(refName(rv))
		if names[k] {
			return nil, nil, false
		}
		names[k] = true
	}
	var preds []Pred
	var cols []*pg_query.Node
	for _, rv := range rvs {
		tbl, _ := lookup(rv, cat)
		col, ok := rowsColumn(s.FromClause, s.WhereClause, refName(rv), tbl, o, n, true)
		if !ok {
			return nil, nil, false
		}
		preds = append(preds, Pred{Table: tbl, Col: n})
		cols = append(cols, col)
		n++
	}
	return preds, cols, true
}

// planGrouped plans a SELECT with GROUP BY or HAVING: the rows it read are
// listed, once, in the first row.
func planGrouped(s *pg_query.SelectStmt, cat Catalog, o Options) *Plan {
	const reason = "GROUP BY or HAVING"
	switch window, filter, vol := funcCalls(s); {
	case len(s.DistinctClause) > 0:
		return &Plan{Kind: Untracked, Reason: "DISTINCT"}
	case len(s.WindowClause) > 0:
		return &Plan{Kind: Untracked, Reason: "WINDOW clause"}
	case window:
		return &Plan{Kind: Untracked, Reason: "aggregate or window function"}
	case filter:
		return &Plan{Kind: Untracked, Reason: "aggregate with FILTER"}
	case vol:
		return &Plan{Kind: Untracked, Reason: "volatile function in an aggregate query"}
	case s.LimitCount != nil || s.LimitOffset != nil:
		return &Plan{Kind: Untracked, Reason: "GROUP BY with LIMIT"}
	}
	ps, cs, ok := readLists(s, cat, o, 0)
	if !ok {
		return &Plan{Kind: Untracked, Reason: reason}
	}
	p := &Plan{Kind: AggRead}
	l := &lists{}
	l.addReads(ps, cs)
	if !l.finish(p, &s.TargetList, true) {
		return &Plan{Kind: Untracked, Reason: reason}
	}
	for _, pr := range p.Preds {
		p.Groups = append(p.Groups, Group{Table: pr.Table})
	}
	return p
}

// cteWrites adds the usual hidden RETURNING columns to each INSERT,
// UPDATE or DELETE on a watched table inside WITH, and to l a column of
// the main query that lists the rows each one wrote. root is the whole
// statement: a WITH query whose rows are read with * or as a whole row
// would show the hidden columns, so it is left alone.
func cteWrites(w *pg_query.WithClause, root proto.Message, cat Catalog, l *lists) {
	if w == nil || w.Recursive {
		return
	}
	for _, c := range w.Ctes {
		cte := c.GetCommonTableExpr()
		if cte == nil || cte.Ctequery == nil {
			continue
		}
		q := cte.Ctequery
		var rel *pg_query.RangeVar
		var ret *[]*pg_query.Node
		var from []*pg_query.Node
		switch {
		case q.GetInsertStmt() != nil && q.GetInsertStmt().WithClause == nil:
			i := q.GetInsertStmt()
			rel, ret = i.Relation, &i.ReturningList
		case q.GetUpdateStmt() != nil && q.GetUpdateStmt().WithClause == nil:
			u := q.GetUpdateStmt()
			rel, ret, from = u.Relation, &u.ReturningList, u.FromClause
		case q.GetDeleteStmt() != nil && q.GetDeleteStmt().WithClause == nil:
			d := q.GetDeleteStmt()
			rel, ret, from = d.Relation, &d.ReturningList, d.UsingClause
		default:
			continue
		}
		if readsWhole(root, cte.Ctename, q) {
			continue
		}
		before := len(*ret)
		wp := planWrite(rel, ret, from, cat)
		if wp.Kind != Write {
			continue
		}
		cols := make([]string, len(*ret)-before)
		for i := range cols {
			cols[i] = `_isowatch_w.` + quoteIdent(hiddenName(i))
		}
		tt, err := pg_query.Parse("SELECT (SELECT coalesce(json_agg(json_build_array(" + strings.Join(cols, ", ") +
			")), '[]'::json) FROM " + quoteIdent(cte.Ctename) + " _isowatch_w)::text AS " + hiddenName(l.n))
		if err != nil {
			*ret = (*ret)[:before]
			continue
		}
		l.writes = append(l.writes, WriteList{Table: wp.Groups[0].Table, Col: l.n})
		l.cols = append(l.cols, tt.Stmts[0].Stmt.GetSelectStmt().TargetList[0])
		l.n++
	}
}

// readsWhole reports whether the WITH query name is read with * or as a
// whole row anywhere in the statement, outside its own query q: then extra
// RETURNING columns would show up in the result.
func readsWhole(root proto.Message, name string, q *pg_query.Node) bool {
	refs := map[string]bool{name: true}
	found := false
	// The names it is known by: its own, and its aliases.
	var aliases func(protoreflect.Message)
	aliases = func(msg protoreflect.Message) {
		if rv, ok := msg.Interface().(*pg_query.RangeVar); ok {
			if rv.Schemaname == "" && rv.Relname == name {
				refs[refName(rv)] = true
			}
			return
		}
		rangeMsg(msg, aliases)
	}
	aliases(root.ProtoReflect())

	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if found {
			return
		}
		switch m := msg.Interface().(type) {
		case *pg_query.Node:
			if m == q {
				return // its own RETURNING * is fine
			}
		case *pg_query.SelectStmt:
			if fromHas(m.FromClause, name) && hasStar(m.TargetList, refs) {
				found = true
				return
			}
		case *pg_query.UpdateStmt:
			if fromHas(m.FromClause, name) && hasStar(m.ReturningList, refs) {
				found = true
				return
			}
		case *pg_query.DeleteStmt:
			if fromHas(m.UsingClause, name) && hasStar(m.ReturningList, refs) {
				found = true
				return
			}
		case *pg_query.ColumnRef:
			if len(m.Fields) == 1 {
				if s := m.Fields[0].GetString_(); s != nil && refs[s.Sval] {
					found = true // a whole row, like row_to_json(sub)
				}
			}
			return
		}
		rangeMsg(msg, walk)
	}
	walk(root.ProtoReflect())
	return found
}

// fromHas reports whether a FROM list reads the WITH query name directly
// or in a join.
func fromHas(items []*pg_query.Node, name string) bool {
	for _, it := range items {
		switch {
		case it.GetRangeVar() != nil:
			if rv := it.GetRangeVar(); rv.Schemaname == "" && rv.Relname == name {
				return true
			}
		case it.GetJoinExpr() != nil:
			if fromHas([]*pg_query.Node{it.GetJoinExpr().Larg, it.GetJoinExpr().Rarg}, name) {
				return true
			}
		}
	}
	return false
}

// hasStar reports whether a target list has * or ref.* for one of refs.
func hasStar(targets []*pg_query.Node, refs map[string]bool) bool {
	star := false
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if star {
			return
		}
		if c, ok := msg.Interface().(*pg_query.ColumnRef); ok {
			n := len(c.Fields)
			if n > 0 && c.Fields[n-1].GetAStar() != nil {
				if n == 1 {
					star = true
				} else if s := c.Fields[n-2].GetString_(); s != nil && refs[s.Sval] {
					star = true
				}
			}
			return
		}
		if _, ok := msg.Interface().(*pg_query.SubLink); ok {
			return // a subquery's * is its own
		}
		rangeMsg(msg, walk)
	}
	for _, t := range targets {
		walk(t.ProtoReflect())
	}
	return star
}

// rangeMsg calls f on each message field of msg, and each message in its
// lists.
func rangeMsg(msg protoreflect.Message, f func(protoreflect.Message)) {
	msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				f(l.Get(i).Message())
			}
		case fd.Message() != nil && !fd.IsMap():
			f(v.Message())
		}
		return true
	})
}

// planSelectWith plans a SELECT with WITH queries: the main query as usual,
// with the names of the WITH queries hiding tables of the same name, and
// the rows written inside WITH listed (see cteWrites).
func planSelectWith(s *pg_query.SelectStmt, root proto.Message, cat Catalog, o Options) *Plan {
	w := s.WithClause
	if w.Recursive {
		return &Plan{Kind: Untracked, Reason: "WITH RECURSIVE query"}
	}
	sc := shadow(cat, w)
	s.WithClause = nil
	p := planSelect(s, sc, o)
	s.WithClause = w
	p.MayCheck = false // CheckOf takes no WITH
	if p.Kind == Untracked && p.Reason != reasonNoWatched {
		return p
	}
	start := 0
	if p.Kind != Untracked {
		start = p.Hidden
	}
	l := &lists{n: start}
	cteWrites(w, root, sc, l)
	if p.Kind == Untracked {
		if len(l.cols) == 0 || len(s.DistinctClause) > 0 {
			return &Plan{Kind: Untracked, Reason: "WITH query"}
		}
		p = &Plan{Kind: AggRead}
	}
	// One row for an aggregate without GROUP BY; otherwise send the lists
	// in the first row only, unless rows are locked (window functions are
	// not allowed with FOR UPDATE).
	single := p.Kind == AggRead && len(s.GroupClause) == 0 && s.HavingClause == nil && len(p.Groups) > 0
	once := !single && len(s.LockingClause) == 0
	l.finish(p, &s.TargetList, once)
	return p
}

// withCatalog returns cat with the names of the WITH queries hidden, or
// cat itself when there are none.
func withCatalog(w *pg_query.WithClause, cat Catalog) Catalog {
	if w == nil {
		return cat
	}
	return shadow(cat, w)
}

// writesInWith adds the rows written inside the WITH queries of an INSERT,
// UPDATE or DELETE to its RETURNING. RETURNING gives them in every row,
// as window functions are not allowed there.
func writesInWith(p *Plan, w *pg_query.WithClause, root proto.Message, cat Catalog, returning *[]*pg_query.Node) {
	if w == nil {
		return
	}
	l := &lists{n: p.Hidden}
	cteWrites(w, root, cat, l)
	l.finish(p, returning, false)
}
