// Package rewrite adds hidden columns to SQL statements so IsoWatch can see
// which row versions a statement read or wrote.
//
// For a SELECT on a watched table it appends, per table:
//
//	alias.xmin::text, alias.pk1::text, ...
//
// For an aggregate SELECT over one watched table (for example
// SELECT count(*) FROM doctors WHERE on_call) it appends one column holding
// every row the aggregate read, from a subquery with the same FROM and WHERE:
//
//	(SELECT coalesce(json_agg(json_build_array(t.xmin::text, t.pk1::text, ...)), '[]') FROM t WHERE ...)::text
//
// The subquery is part of the same statement, so PostgreSQL runs it on the
// same snapshot and it reports exactly the versions the aggregate saw.
//
// For INSERT, UPDATE and DELETE on a watched table it appends to RETURNING
// (this needs PostgreSQL 18 or newer):
//
//	old.xmin::text, old.pk1::text, ..., new.xmin::text, new.pk1::text, ...
//
// When an aggregate reads rows by a condition, as count(*) does, the
// statement also returns its snapshot, and an UPDATE or DELETE also returns
// the rows its aggregate subqueries read. See pred.go.
//
// The rule is: when in doubt, do not rewrite. A statement that is not
// rewritten still runs exactly as written, it is just not tracked. A wrong
// rewrite could make a query fail, which would abort the user's transaction.
package rewrite

import (
	"strconv"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Table describes one watched table.
type Table struct {
	Schema string
	Name   string
	PK     []string // primary key columns, in order
	// Unqualified is true when the bare table name resolves to this table
	// with the default search_path, so queries may omit the schema.
	Unqualified bool
	// Columns lists the table's columns. It tells whether a bare column
	// name in a subquery belongs to this table or to the outer query.
	// Without it, a subquery with bare column names is not used as a
	// condition (see pred.go).
	Columns []string
	// RowSecurity is true when row level security is on for the table.
	// The same condition may then choose different rows for different
	// users, so it is not used as a condition.
	RowSecurity bool
	// Qualified is schema.name, kept so it is not built again for every
	// row. The catalogs fill it in; when it is empty, QualifiedName builds
	// it.
	Qualified string
}

// QualifiedName returns schema.name.
func (t *Table) QualifiedName() string {
	if t.Qualified != "" {
		return t.Qualified
	}
	return t.Schema + "." + t.Name
}

// Catalog finds watched tables.
type Catalog interface {
	// Lookup returns the watched table for a name as written in SQL.
	// schema is "" when the SQL did not give one.
	Lookup(schema, name string) (*Table, bool)
}

// Kind tells the caller what to do with a statement.
type Kind int

const (
	// Untracked: run the original SQL and record nothing.
	Untracked Kind = iota
	// Read: a SELECT with hidden version columns.
	Read
	// AggRead: an aggregate SELECT with one hidden column listing the rows it read
	// as a JSON array of [xmin, pk...] arrays.
	AggRead
	// Write: an INSERT, UPDATE or DELETE with hidden RETURNING columns.
	Write
	// Savepoint, Release, RollbackTo: savepoint commands to track.
	Savepoint
	Release
	RollbackTo
	// Forbidden: BEGIN, COMMIT, ROLLBACK and friends must go through the
	// IsoWatch transaction methods instead.
	Forbidden
)

// Group describes one block of hidden columns.
// Read groups have 1+len(PK) columns (xmin, pk...).
// Write groups have 2*(1+len(PK)) columns (old xmin, old pk..., new xmin, new pk...).
type Group struct {
	Table *Table
}

// Plan is the result of planning one statement.
type Plan struct {
	Kind   Kind
	SQL    string  // SQL to send (rewritten, or the original)
	Groups []Group // hidden column groups, in order
	Hidden int     // total hidden columns at the end of each row
	Name   string  // savepoint name, for savepoint kinds
	Reason string  // why a statement is untracked (for metrics and logs)
	// SetsIsolation is true for SET TRANSACTION style statements. After one,
	// IsoWatch no longer trusts the isolation level it was given.
	SetsIsolation bool
	// Watched is true when the statement reads or writes a watched table
	// anywhere, including inside subqueries and CTEs. Tracked statements
	// always have it. It is used for coverage counts only. A statement that
	// cannot be parsed has it too, because IsoWatch cannot tell.
	Watched bool
	// Normalized is the original SQL with literal values replaced by $1,
	// $2, ... It is set when Watched is true and the SQL can be normalized.
	Normalized string
	// Preds are the reads by condition (see pred.go). An AggRead has one;
	// a Write has one per aggregate subquery IsoWatch can follow.
	Preds []Pred
	// Snap is 1 + the index of the hidden column that holds the
	// statement's snapshot, or 0 when there is none.
	Snap int
	// WriteLists are the rows written by INSERT, UPDATE or DELETE inside
	// WITH (see lists.go).
	WriteLists []WriteList
	// Insert is true for an INSERT.
	Insert bool
	// MayCheck is true for a SELECT of one table that a later INSERT can
	// check (see CheckOf).
	MayCheck bool
	// Checks are the conditions of earlier reads that WithChecks added to
	// an INSERT (see check.go).
	Checks []Check
}

// Generic reasons that Make replaces with a more precise one when the
// statement uses a watched table.
const (
	reasonNoWatched     = "no watched table"
	reasonStatementType = "statement type not tracked"
)

// Options change how statements are rewritten.
type Options struct {
	// MaxAggRows caps how many row versions the hidden column of an
	// aggregate lists, so PostgreSQL can stop early instead of building a
	// list of every row a big count(*) read. 0 means no cap. Set it one
	// above the most reads a transaction records, so the caller can still
	// tell that rows were cut.
	MaxAggRows int
}

// Make plans one SQL string, with no cap on aggregate rows.
func Make(sql string, cat Catalog) *Plan { return MakeWith(sql, cat, Options{}) }

// MakeWith plans one SQL string.
func MakeWith(sql string, cat Catalog, o Options) *Plan {
	tree, err := pg_query.Parse(sql)
	if err != nil {
		return &Plan{Kind: Untracked, SQL: sql, Reason: "parse error", Watched: true}
	}
	// Look for watched tables before planning, which changes the tree.
	watched := usesWatched(tree, cat)
	p := makeFromTree(sql, tree, cat, o)
	if p.Kind == Read || p.Kind == AggRead || p.Kind == Write {
		watched = true
	}
	if watched {
		p.Watched = true
		p.Normalized = Normalize(sql)
		if p.Kind == Untracked && len(tree.Stmts) == 1 {
			p.Reason = refineReason(tree.Stmts[0].Stmt, p.Reason)
		}
	}
	return p
}

// makeFromTree plans a parsed SQL string. It may change the tree.
func makeFromTree(sql string, tree *pg_query.ParseResult, cat Catalog, o Options) *Plan {
	if len(tree.Stmts) != 1 {
		return &Plan{Kind: Untracked, SQL: sql, Reason: "multiple statements"}
	}
	stmt := tree.Stmts[0].Stmt

	if ts := stmt.GetTransactionStmt(); ts != nil {
		switch ts.Kind {
		case pg_query.TransactionStmtKind_TRANS_STMT_SAVEPOINT:
			return &Plan{Kind: Savepoint, SQL: sql, Name: strings.ToLower(ts.SavepointName)}
		case pg_query.TransactionStmtKind_TRANS_STMT_RELEASE:
			return &Plan{Kind: Release, SQL: sql, Name: strings.ToLower(ts.SavepointName)}
		case pg_query.TransactionStmtKind_TRANS_STMT_ROLLBACK_TO:
			return &Plan{Kind: RollbackTo, SQL: sql, Name: strings.ToLower(ts.SavepointName)}
		default:
			return &Plan{Kind: Forbidden, SQL: sql, Reason: "transaction control must use Tx methods"}
		}
	}

	if vs := stmt.GetVariableSetStmt(); vs != nil {
		name := strings.ToLower(vs.Name)
		return &Plan{Kind: Untracked, SQL: sql, Reason: "SET statement",
			SetsIsolation: name == "transaction" || name == "transaction_isolation"}
	}

	var p *Plan
	switch {
	case stmt.GetSelectStmt() != nil:
		if s := stmt.GetSelectStmt(); s.WithClause != nil {
			p = planSelectWith(s, tree, cat, o)
		} else {
			p = planSelect(s, cat, o)
		}
	case stmt.GetUpdateStmt() != nil:
		u := stmt.GetUpdateStmt()
		wc := withCatalog(u.WithClause, cat)
		p = planWrite(u.Relation, &u.ReturningList, u.FromClause, wc)
		if p.Kind == Write {
			exprs := []*pg_query.Node{u.WhereClause}
			for _, t := range u.TargetList {
				if rt := t.GetResTarget(); rt != nil {
					exprs = append(exprs, rt.Val)
				}
			}
			addConditions(p, &u.ReturningList, exprs, wc, o)
			writesInWith(p, u.WithClause, tree, wc, &u.ReturningList)
		}
	case stmt.GetDeleteStmt() != nil:
		d := stmt.GetDeleteStmt()
		wc := withCatalog(d.WithClause, cat)
		p = planWrite(d.Relation, &d.ReturningList, d.UsingClause, wc)
		if p.Kind == Write {
			addConditions(p, &d.ReturningList, []*pg_query.Node{d.WhereClause}, wc, o)
			writesInWith(p, d.WithClause, tree, wc, &d.ReturningList)
		}
	case stmt.GetInsertStmt() != nil:
		i := stmt.GetInsertStmt()
		wc := withCatalog(i.WithClause, cat)
		p = planWrite(i.Relation, &i.ReturningList, nil, wc)
		if p.Kind == Write {
			p.Insert = true
			addNotExists(p, i, wc)
			writesInWith(p, i.WithClause, tree, wc, &i.ReturningList)
		}
	case stmt.GetMergeStmt() != nil:
		// MERGE takes RETURNING old and new like the other writes
		// (PostgreSQL 18). A row the MERGE leaves alone (DO NOTHING) returns
		// nothing, and is not a write. The rows it reads from its source are
		// not tracked, as with UPDATE ... FROM.
		mg := stmt.GetMergeStmt()
		wc := withCatalog(mg.WithClause, cat)
		p = planWrite(mg.Relation, &mg.ReturningList, []*pg_query.Node{mg.SourceRelation}, wc)
		if p.Kind == Write {
			writesInWith(p, mg.WithClause, tree, wc, &mg.ReturningList)
		}
	default:
		return &Plan{Kind: Untracked, SQL: sql, Reason: "statement type not tracked"}
	}
	if p.Kind == Untracked {
		p.SQL = sql
		return p
	}
	out, err := pg_query.Deparse(tree)
	if err != nil {
		return &Plan{Kind: Untracked, SQL: sql, Reason: "deparse error"}
	}
	p.SQL = out
	return p
}

func lookup(rv *pg_query.RangeVar, cat Catalog) (*Table, bool) {
	if rv == nil || rv.Catalogname != "" {
		return nil, false
	}
	return cat.Lookup(rv.Schemaname, rv.Relname)
}

// refName is the name SQL uses to refer to a table in FROM: the alias if
// there is one, otherwise the bare table name.
func refName(rv *pg_query.RangeVar) string {
	if rv.Alias != nil && rv.Alias.Aliasname != "" {
		return rv.Alias.Aliasname
	}
	return rv.Relname
}

// colText builds "qualifier.column::text AS __isowatch_N". The unique name
// keeps hidden columns from clashing with yours, for example in ORDER BY id.
func colText(qualifier, column string, n int) *pg_query.Node {
	ref := pg_query.MakeColumnRefNode([]*pg_query.Node{
		pg_query.MakeStrNode(qualifier),
		pg_query.MakeStrNode(column),
	}, -1)
	cast := &pg_query.TypeCast{
		Arg: ref,
		TypeName: &pg_query.TypeName{
			Names:    []*pg_query.Node{pg_query.MakeStrNode("text")},
			Typemod:  -1,
			Location: -1,
		},
		Location: -1,
	}
	return pg_query.MakeResTargetNodeWithNameAndVal(hiddenName(n), &pg_query.Node{Node: &pg_query.Node_TypeCast{TypeCast: cast}}, -1)
}

func hiddenName(n int) string {
	return "__isowatch_" + strconv.Itoa(n)
}

// aggregates are built-in aggregate functions. If one appears in a SELECT
// list, adding a plain column would break the query, so we skip it.
var aggregates = map[string]bool{
	"count": true, "sum": true, "avg": true, "min": true, "max": true,
	"array_agg": true, "string_agg": true, "json_agg": true, "jsonb_agg": true,
	"json_object_agg": true, "jsonb_object_agg": true, "bool_and": true,
	"bool_or": true, "every": true, "bit_and": true, "bit_or": true, "bit_xor": true,
	"xmlagg": true, "stddev": true, "stddev_pop": true, "stddev_samp": true,
	"variance": true, "var_pop": true, "var_samp": true, "corr": true,
	"covar_pop": true, "covar_samp": true, "regr_avgx": true, "regr_avgy": true,
	"regr_count": true, "regr_intercept": true, "regr_r2": true, "regr_slope": true,
	"regr_sxx": true, "regr_sxy": true, "regr_syy": true, "mode": true,
	"percentile_cont": true, "percentile_disc": true, "rank": true,
	"dense_rank": true, "percent_rank": true, "cume_dist": true,
	"any_value": true, "range_agg": true, "range_intersect_agg": true,
	"json_arrayagg": true, "json_objectagg": true,
}

// hasAggregate walks any protobuf message and reports whether it contains
// an aggregate or window function call.
func hasAggregate(m proto.Message) bool {
	found := false
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if found {
			return
		}
		if fc, ok := msg.Interface().(*pg_query.FuncCall); ok {
			if fc.Over != nil || fc.AggStar || fc.AggDistinct || fc.AggFilter != nil || len(fc.AggOrder) > 0 || fc.AggWithinGroup {
				found = true
				return
			}
			if n := len(fc.Funcname); n > 0 {
				if s := fc.Funcname[n-1].GetString_(); s != nil && aggregates[strings.ToLower(s.Sval)] {
					found = true
					return
				}
			}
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
			return !found
		})
	}
	walk(m.ProtoReflect())
	return found
}

// collectTables gathers watched tables that appear directly in FROM,
// including inside plain joins. Subqueries and functions are skipped.
func collectTables(items []*pg_query.Node, cat Catalog, out *[]*pg_query.RangeVar) {
	for _, it := range items {
		switch {
		case it.GetRangeVar() != nil:
			if _, ok := lookup(it.GetRangeVar(), cat); ok {
				*out = append(*out, it.GetRangeVar())
			}
		case it.GetJoinExpr() != nil:
			j := it.GetJoinExpr()
			// A join with its own alias hides the inner table names.
			if j.Alias != nil {
				continue
			}
			collectTables([]*pg_query.Node{j.Larg, j.Rarg}, cat, out)
		}
	}
}

func planSelect(s *pg_query.SelectStmt, cat Catalog, o Options) *Plan {
	switch {
	case s.Op != pg_query.SetOperation_SET_OPERATION_UNDEFINED && s.Op != pg_query.SetOperation_SETOP_NONE:
		return &Plan{Kind: Untracked, Reason: "UNION, INTERSECT or EXCEPT"}
	case len(s.ValuesLists) > 0:
		return &Plan{Kind: Untracked, Reason: "VALUES list"}
	case s.IntoClause != nil:
		return &Plan{Kind: Untracked, Reason: "SELECT INTO"}
	case s.WithClause != nil:
		return &Plan{Kind: Untracked, Reason: "WITH query"}
	case len(s.GroupClause) > 0 || s.GroupDistinct || s.HavingClause != nil:
		return planGrouped(s, cat, o)
	case len(s.DistinctClause) > 0:
		return &Plan{Kind: Untracked, Reason: "DISTINCT"}
	case len(s.WindowClause) > 0:
		return &Plan{Kind: Untracked, Reason: "WINDOW clause"}
	}
	if len(s.FromClause) == 0 {
		if p, ok := planExists(s, cat); ok {
			return p
		}
	}
	for _, t := range s.TargetList {
		if hasAggregate(t) {
			return planAggregate(s, cat, o)
		}
	}
	for _, sc := range s.SortClause {
		if hasAggregate(sc) {
			return planAggregate(s, cat, o)
		}
	}

	var rvs []*pg_query.RangeVar
	collectTables(s.FromClause, cat, &rvs)
	if len(rvs) == 0 {
		return &Plan{Kind: Untracked, Reason: "no watched table"}
	}
	// Two references with the same name would be ambiguous.
	names := map[string]bool{}
	for _, rv := range rvs {
		n := strings.ToLower(refName(rv))
		if names[n] {
			return &Plan{Kind: Untracked, Reason: "ambiguous table reference"}
		}
		names[n] = true
	}

	p := &Plan{Kind: Read}
	if len(rvs) == 1 {
		_, _, p.MayCheck = checkShape(s, cat)
	}
	for _, rv := range rvs {
		tbl, _ := lookup(rv, cat)
		ref := refName(rv)
		s.TargetList = append(s.TargetList, colText(ref, "xmin", p.Hidden))
		for i, pk := range tbl.PK {
			s.TargetList = append(s.TargetList, colText(ref, pk, p.Hidden+1+i))
		}
		p.Groups = append(p.Groups, Group{Table: tbl})
		p.Hidden += 1 + len(tbl.PK)
	}
	return p
}

func aliasIsOldOrNew(rv *pg_query.RangeVar) bool {
	if rv == nil || rv.Alias == nil {
		return false
	}
	a := strings.ToLower(rv.Alias.Aliasname)
	return a == "old" || a == "new"
}

// fromAliasIsOldOrNew reports whether an item of a FROM, USING or MERGE
// source, or a join inside it, is named old or new.
func fromAliasIsOldOrNew(n *pg_query.Node) bool {
	isOldNew := func(a *pg_query.Alias) bool {
		if a == nil {
			return false
		}
		s := strings.ToLower(a.Aliasname)
		return s == "old" || s == "new"
	}
	switch {
	case n == nil:
		return false
	case n.GetRangeVar() != nil:
		return aliasIsOldOrNew(n.GetRangeVar())
	case n.GetRangeSubselect() != nil:
		return isOldNew(n.GetRangeSubselect().Alias)
	case n.GetRangeFunction() != nil:
		return isOldNew(n.GetRangeFunction().Alias)
	case n.GetJoinExpr() != nil:
		j := n.GetJoinExpr()
		return isOldNew(j.Alias) || fromAliasIsOldOrNew(j.Larg) || fromAliasIsOldOrNew(j.Rarg)
	}
	return false
}

func planWrite(rel *pg_query.RangeVar, returning *[]*pg_query.Node, from []*pg_query.Node, cat Catalog) *Plan {
	tbl, ok := lookup(rel, cat)
	if !ok {
		return &Plan{Kind: Untracked, Reason: "no watched table"}
	}
	// RETURNING old.x and new.x would be ambiguous if a table is aliased
	// "old" or "new".
	if aliasIsOldOrNew(rel) {
		return &Plan{Kind: Untracked, Reason: "table alias named old or new"}
	}
	for _, f := range from {
		if fromAliasIsOldOrNew(f) {
			return &Plan{Kind: Untracked, Reason: "table alias named old or new"}
		}
	}
	n := 0
	for _, side := range []string{"old", "new"} {
		*returning = append(*returning, colText(side, "xmin", n))
		n++
		for _, pk := range tbl.PK {
			*returning = append(*returning, colText(side, pk, n))
			n++
		}
	}
	return &Plan{Kind: Write, Groups: []Group{{Table: tbl}}, Hidden: 2 * (1 + len(tbl.PK))}
}

// Normalize replaces literal values with placeholders so statements can be
// stored without data. It returns "" if the SQL cannot be parsed.
func Normalize(sql string) string {
	n, err := pg_query.Normalize(sql)
	if err != nil {
		return ""
	}
	return n
}

// volatile functions give a different answer each time they run. The hidden
// subquery evaluates the WHERE clause a second time, so with one of these it
// could list rows the aggregate did not read. Such queries are not tracked.
var volatile = map[string]bool{
	"random": true, "random_normal": true, "setseed": true, "nextval": true,
	"setval": true, "clock_timestamp": true, "timeofday": true,
	"gen_random_uuid": true, "uuidv4": true, "uuidv7": true,
	"uuid_generate_v1": true, "uuid_generate_v1mc": true, "uuid_generate_v4": true,
	"pg_sleep": true, "txid_current": true, "pg_current_xact_id": true,
}

// funcCalls reports whether m contains a window function, an aggregate FILTER,
// or a call to a volatile function.
func funcCalls(m proto.Message) (window, filter, vol bool) {
	var walk func(protoreflect.Message)
	walk = func(msg protoreflect.Message) {
		if fc, ok := msg.Interface().(*pg_query.FuncCall); ok {
			if fc.Over != nil {
				window = true
			}
			if fc.AggFilter != nil {
				filter = true
			}
			if n := len(fc.Funcname); n > 0 {
				if s := fc.Funcname[n-1].GetString_(); s != nil && volatile[strings.ToLower(s.Sval)] {
					vol = true
				}
			}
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
	walk(m.ProtoReflect())
	return
}

// quoteIdent quotes an identifier for use in SQL text.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// planAggregate handles a SELECT whose result is computed from aggregates.
// Only simple shapes are tracked: one watched table directly in FROM, or
// two joined by an inner join (see pred.go); no window functions, no
// FILTER, nothing volatile. Everything else stays untracked, as the
// package rule says.
func planAggregate(s *pg_query.SelectStmt, cat Catalog, o Options) *Plan {
	single := len(s.FromClause) == 1 && s.FromClause[0].GetRangeVar() != nil
	if single {
		rv := s.FromClause[0].GetRangeVar()
		if _, ok := lookup(rv, cat); !ok {
			return &Plan{Kind: Untracked, Reason: "no watched table"}
		}
		if aliasIsOldOrNew(rv) {
			return &Plan{Kind: Untracked, Reason: "table alias named old or new"}
		}
	}
	window, filter, vol := funcCalls(s)
	switch {
	case window:
		return &Plan{Kind: Untracked, Reason: "aggregate or window function"}
	case filter:
		return &Plan{Kind: Untracked, Reason: "aggregate with FILTER"}
	case vol:
		return &Plan{Kind: Untracked, Reason: "volatile function in an aggregate query"}
	}

	// The hidden columns are subqueries with copies of the real FROM and
	// WHERE. When the conditions mean the same rows in every session, the
	// snapshot is returned too, so the checker can tell which rows the
	// aggregate could not see.
	preds, cols, ok := aggReads(s, cat, o, 0, false)
	if !ok && !single && s.WithClause == nil {
		// An outer join, more tables, or a subquery in FROM: the rows of
		// each watched table directly in FROM, without a condition.
		preds, cols, ok = tableLists(s, cat, o, 0)
	}
	if !ok {
		if single {
			return &Plan{Kind: Untracked, Reason: "aggregate template error"}
		}
		return &Plan{Kind: Untracked, Reason: "aggregate over a join or subquery"}
	}
	p := &Plan{Kind: AggRead, Hidden: len(cols), Preds: preds}
	for _, pr := range preds {
		p.Groups = append(p.Groups, Group{Table: pr.Table})
	}
	s.TargetList = append(s.TargetList, cols...)
	for _, pr := range preds {
		if pr.Text == "" {
			continue
		}
		if snap, ok := snapColumn(len(cols)); ok {
			s.TargetList = append(s.TargetList, snap)
			p.Snap, p.Hidden = len(cols)+1, len(cols)+1
		} else {
			for i := range p.Preds {
				p.Preds[i].Text, p.Preds[i].Params = "", nil
			}
		}
		break
	}
	return p
}
