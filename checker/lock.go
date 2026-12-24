package checker

import "strings"

// PostgreSQL does not accept FOR UPDATE in every query. A count, a GROUP BY
// or a DISTINCT returns no single row that could be locked:
//
//	ERROR:  FOR UPDATE is not allowed with aggregate functions
//
// On a query that gets its rows from a subquery it is accepted, but can lock
// the wrong rows, or none. An alert must not suggest SQL that fails or does
// not help, so lockFor looks at the query first.
//
// It reads only the words of the query. That is enough here, and it keeps
// this package free of C code (the full SQL parser is in capture/rewrite).
// Whenever it is not sure, the advice is to lock the rows in a statement of
// their own, which always works.

// lockHow is how a transaction can lock the rows a query read.
type lockHow int

const (
	// lockBefore: with another statement, before the query.
	lockBefore lockHow = iota
	// lockAdd: with FOR UPDATE at the end of the query.
	lockAdd
	// lockHas: the query already locks them.
	lockHas
)

// lockPlan is what lockFor found out about a query.
type lockPlan struct {
	how lockHow
	// first is the statement to run before the query, for lockBefore. It is
	// empty when it cannot be made from the query.
	first string
	// why is the part of the query that PostgreSQL refuses together with
	// FOR UPDATE, for example "count". Empty when that is not certain.
	why string
}

// lockFor tells how to lock the rows of table ("schema.name") that the
// query sql read.
func lockFor(sql, table string) lockPlan {
	toks, ok := scanSQL(sql)
	for len(toks) > 0 && toks[len(toks)-1].kind == ';' {
		toks = toks[:len(toks)-1]
	}
	if !ok || len(toks) == 0 || !toks[0].is("select") {
		return lockPlan{} // WITH, UPDATE, DECLARE CURSOR, ...
	}

	const (
		inTargets = iota // SELECT ...
		inFrom           // FROM ...
		inWhere          // WHERE ...
		inTail           // GROUP BY, ORDER BY, LIMIT, FOR UPDATE, ...
	)
	clause := inTargets
	from, end := 0, 0 // the bytes of "FROM ... WHERE ..."
	var (
		why       string // refused by PostgreSQL
		unsure    bool   // may be refused, or may lock too little
		complex   bool   // like unsure, and first cannot be made either
		named     bool   // table is in the FROM clause of the query itself
		locks     bool   // FOR UPDATE or FOR NO KEY UPDATE
		locksSome bool   // with OF: only some tables
	)
	refuse := func(what string) {
		if why == "" {
			why = what
		}
	}

	for i, t := range toks {
		prev, next := tokAt(toks, i-1), tokAt(toks, i+1)
		if t.sub > 0 {
			// Rows of the table that a subquery reads are not locked by a
			// FOR UPDATE at the end of the outer query.
			if t.names(table, prev, tokAt(toks, i-2)) && next.kind != '.' && next.kind != '(' {
				complex = true
			}
			continue
		}
		label := prev.kind == '.' || prev.is("as") // a.order, AS limit
		if t.depth == 0 && t.kind == 'w' && !label {
			switch t.text {
			case "from":
				// a IS DISTINCT FROM b
				if clause == inTargets && !(prev.is("distinct") && (tokAt(toks, i-2).is("is") || tokAt(toks, i-2).is("not"))) {
					clause, from = inFrom, t.pos
				}
			case "where":
				clause = inWhere
			case "group":
				refuse("GROUP BY")
				clause = inTail
			case "having", "union", "intersect", "except":
				refuse(strings.ToUpper(t.text))
				complex = complex || t.text != "having"
				clause = inTail
			case "window", "order", "limit", "offset", "fetch":
				clause = inTail
			case "for":
				clause = inTail
				locks = locks || next.is("update") || next.is("no")
			case "of":
				locksSome = locksSome || clause == inTail
			case "into":
				complex = complex || clause == inTargets
			}
		}
		if clause == inFrom || clause == inWhere {
			end = t.end
		}
		switch clause {
		case inFrom:
			switch {
			case (t.is("left") || t.is("right") || t.is("full")) && (next.is("join") || next.is("outer")):
				// The rows of one side can be missing, and PostgreSQL does
				// not lock those.
				unsure, complex = true, true
			case t.kind == '(' && next.kind == 'w' && opensQuery[next.text]:
				complex = true // FROM (SELECT ...) x
			case next.kind != '.' && next.kind != '(' && t.names(table, prev, tokAt(toks, i-2)):
				named = true
			}
		case inTargets, inTail:
			if i == 1 && t.is("distinct") {
				refuse("DISTINCT")
			}
			if t.is("over") && prev.kind == ')' {
				refuse("a window function")
			}
			if next.kind != '(' || (t.kind != 'w' && t.kind != 'q') || prev.is("as") || (prev.kind == ':' && tokAt(toks, i-2).kind == ':') {
				continue // not a function call: x::numeric(10,2) is a type
			}
			switch {
			case aggregates[t.text]:
				refuse(t.text)
			case !scalars[t.text] && !beforeBracket[t.text]:
				unsure = true // an aggregate or a set of rows, for all we know
			}
		}
	}

	switch {
	case locks && !locksSome && !complex && named:
		return lockPlan{how: lockHas}
	case why == "" && !unsure && !complex && !locksSome && named:
		return lockPlan{how: lockAdd}
	case complex || !named || from >= end:
		return lockPlan{why: why}
	}
	return lockPlan{why: why, first: "SELECT 1 " + sql[from:end] + " FOR UPDATE"}
}

// lockAdvice says how to lock the rows that the stale reads of an anomaly
// saw: one or more sentences, without the last full stop.
func lockAdvice(a Anomaly) string {
	var add, out []string
	for _, st := range staleReads(a) {
		p := lockFor(st.SQL, st.Table)
		switch p.how {
		case lockAdd:
			add = append(add, st.SQL)
		case lockBefore:
			first := "SELECT ... FROM " + st.Table + " WHERE ... FOR UPDATE"
			if p.first != "" {
				first = p.first
			}
			s := "Lock the rows before " + quoteList([]string{st.SQL}) + " reads them: run " + quoteList([]string{first}) + " first, in the same transaction"
			if p.why != "" {
				s += " (PostgreSQL does not accept FOR UPDATE in a query with " + p.why + ")"
			}
			out = append(out, s)
		}
	}
	if len(add) > 0 {
		out = append([]string{"Lock the rows when you read them: add FOR UPDATE to " + quoteList(add)}, out...)
	}
	if len(out) == 0 {
		return "Lock the rows when you read them (SELECT ... FOR UPDATE)"
	}
	return strings.Join(out, ". ")
}

// splitRead reports whether, somewhere in the cycle, the stale read and the
// write that followed it ran in two transactions of one request. Only
// possible in ByTrace mode. A lock taken by the read is gone by the time of
// the write then, and no isolation level covers both.
func splitRead(a Anomaly) bool {
	n := len(a.Edges)
	if len(a.Steps) != 2*n {
		return false
	}
	for i, e := range a.Edges {
		if e.Kind != RW && e.Kind != PRW {
			continue
		}
		read, wrote := a.Steps[2*i], a.Steps[2*((i+n-1)%n)+1]
		if read.Txn != "" && wrote.Txn != "" && read.Txn != wrote.Txn {
			return true
		}
	}
	return false
}

// tok is one word, name, value or character of an SQL statement.
type tok struct {
	// kind is 'w' for a word (text is in lower case, as PostgreSQL reads
	// it), 'q' for a "quoted name", 'v' for a value or a parameter, or the
	// character itself.
	kind     byte
	text     string
	pos, end int // its bytes in the statement
	depth    int // brackets around it
	sub      int // brackets around it that hold a subquery
}

func (t tok) is(word string) bool { return t.kind == 'w' && t.text == word }

// names reports whether t is the name of table ("schema.name"), written
// with or without its schema. prev and prev2 are the tokens before t.
func (t tok) names(table string, prev, prev2 tok) bool {
	if t.kind != 'w' && t.kind != 'q' {
		return false
	}
	schema, name, ok := strings.Cut(table, ".")
	if !ok {
		schema, name = "", table
	}
	if t.text != name {
		return false
	}
	if prev.kind == '.' {
		return schema == "" || prev2.text == schema
	}
	return prev.kind == ',' || prev.kind == '(' || prev.is("from") || prev.is("join") || prev.is("only")
}

func tokAt(toks []tok, i int) tok {
	if i < 0 || i >= len(toks) {
		return tok{}
	}
	return toks[i]
}

// scanSQL splits a statement into tokens, the way PostgreSQL does. It
// reports false when a quote, a comment or a bracket is not closed.
func scanSQL(sql string) ([]tok, bool) {
	var toks []tok
	for i := 0; i < len(sql); {
		start := i
		c := sql[i]
		rest := sql[i:]
		kind, text := c, ""
		switch {
		case c == ' ' || (c >= '\t' && c <= '\r'):
			i++
			continue
		case strings.HasPrefix(rest, "--"):
			n := strings.IndexByte(rest, '\n')
			if n < 0 {
				n = len(rest) - 1
			}
			i += n + 1
			continue
		case strings.HasPrefix(rest, "/*"):
			n := commentLen(rest)
			if n < 0 {
				return nil, false
			}
			i += n
			continue
		case c == '\'':
			n := quotedLen(rest, false)
			if n < 0 {
				return nil, false
			}
			i, kind = i+n, 'v'
		case c == '"':
			n := quotedLen(rest, false)
			if n < 0 {
				return nil, false
			}
			i, kind, text = i+n, 'q', strings.ReplaceAll(rest[1:n-1], `""`, `"`)
		case wordStart(c):
			n := 1
			for n < len(rest) && (wordStart(rest[n]) || digit(rest[n]) || rest[n] == '$') {
				n++
			}
			i, kind, text = i+n, 'w', strings.ToLower(rest[:n])
			if n == 1 && strings.Contains("ebxn", text) && strings.HasPrefix(rest[1:], "'") {
				m := quotedLen(rest[1:], text == "e") // E'it\'s', X'1F'
				if m < 0 {
					return nil, false
				}
				i, kind, text = i+m, 'v', ""
			}
		case digit(c):
			n := 1
			for n < len(rest) && (wordStart(rest[n]) || digit(rest[n]) || rest[n] == '.') {
				n++
			}
			i, kind = i+n, 'v'
		case c == '$':
			n := dollarLen(rest)
			if n < 0 {
				return nil, false
			}
			i, kind = i+n, 'v'
		default:
			i++
		}
		toks = append(toks, tok{kind: kind, text: text, pos: start, end: i})
	}

	var open []bool // one per open bracket: does it hold a subquery?
	subs := 0
	for i := range toks {
		if toks[i].kind == ')' {
			if len(open) == 0 {
				return nil, false
			}
			if open[len(open)-1] {
				subs--
			}
			open = open[:len(open)-1]
		}
		toks[i].depth, toks[i].sub = len(open), subs
		if toks[i].kind == '(' {
			next := tokAt(toks, i+1)
			q := next.kind == 'w' && opensQuery[next.text]
			if q {
				subs++
			}
			open = append(open, q)
		}
	}
	return toks, len(open) == 0
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

func wordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

// commentLen is the length of the comment s starts with, or -1 when it is
// not closed. Comments can hold comments in PostgreSQL.
func commentLen(s string) int {
	open := 0
	for i := 0; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			open++
			i++
		case "*/":
			open--
			i++
			if open == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// quotedLen is the length of the quoted text s starts with, or -1 when it
// is not closed. The quote itself is written twice inside. With backslash,
// as in E'it\'s', it can also follow a backslash.
func quotedLen(s string, backslash bool) int {
	q := s[0]
	for i := 1; i < len(s); i++ {
		switch {
		case backslash && s[i] == '\\':
			i++
		case s[i] != q:
		case i+1 < len(s) && s[i+1] == q:
			i++
		default:
			return i + 1
		}
	}
	return -1
}

// dollarLen is the length of the parameter ($1) or the dollar quoted text
// ($$...$$, $tag$...$tag$) s starts with, or -1 when it is not closed.
func dollarLen(s string) int {
	n := 1
	for n < len(s) && (digit(s[n]) || (n > 1 || !digit(s[1])) && wordStart(s[n])) {
		n++
	}
	if n >= len(s) || s[n] != '$' || (n > 1 && digit(s[1])) {
		return n
	}
	tag := s[:n+1]
	end := strings.Index(s[n+1:], tag)
	if end < 0 {
		return -1
	}
	return n + 1 + end + len(tag)
}

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

var (
	// opensQuery are the words that start a subquery after a bracket.
	opensQuery = words("select with values table")

	// aggregates are all aggregate functions PostgreSQL comes with (checked
	// against pg_proc by TestAggregatesMatchPostgres).
	aggregates = words(`any_value array_agg avg bit_and bit_or bit_xor bool_and bool_or corr count covar_pop
		covar_samp cume_dist dense_rank every json_agg json_agg_strict json_arrayagg json_object_agg
		json_object_agg_strict json_object_agg_unique json_object_agg_unique_strict json_objectagg jsonb_agg
		jsonb_agg_strict jsonb_object_agg jsonb_object_agg_strict jsonb_object_agg_unique
		jsonb_object_agg_unique_strict max min mode percent_rank percentile_cont percentile_disc range_agg
		range_intersect_agg rank regr_avgx regr_avgy regr_count regr_intercept regr_r2 regr_slope regr_sxx
		regr_sxy regr_syy stddev stddev_pop stddev_samp string_agg sum var_pop var_samp variance xmlagg`)

	// scalars are common functions that give one value for one row, so they
	// do not get in the way of FOR UPDATE. A function that is not listed is
	// not taken for one.
	scalars = words(`abs age array_length array_to_string btrim cardinality ceil ceiling char_length
		character_length clock_timestamp coalesce concat concat_ws convert_from convert_to date date_part
		date_trunc decode encode extract floor format greatest initcap json_build_array json_build_object
		jsonb_build_array jsonb_build_object jsonb_set least left length lower lpad ltrim make_date md5 mod now
		nullif numeric octet_length overlay pg_typeof position power regexp_replace repeat replace reverse
		right round row_to_json rpad rtrim sha256 sign split_part sqrt strpos substr substring to_char to_date
		to_json to_jsonb to_number to_timestamp translate trim trunc upper`)

	// beforeBracket are words that can stand before a bracket without being
	// a function.
	beforeBracket = words(`all and any array as between by case cast current_time current_timestamp distinct else
		escape exists fetch filter from having ilike in interval is like limit localtime localtimestamp not of
		offset on operator or order over rows range groups row select similar some then time timestamp
		timestamptz to using values when window with within`)
)
