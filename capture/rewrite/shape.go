package rewrite

import (
	"regexp"
	"strconv"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

// Statements that differ only in their constants, like
//
//	UPDATE accounts SET balance = 17 WHERE id = 42
//	UPDATE accounts SET balance = 9 WHERE id = 7
//
// have the same shape: the SQL with each constant replaced by a
// placeholder, here UPDATE accounts SET balance = $1 WHERE id = $2. Apps
// that write values into the SQL text (the simple query protocol, client
// side interpolation, SQL built with Sprintf) send a new text for almost
// every statement, so a cache by text never finds them, and planning one
// (parse, rewrite, deparse) takes tens of microseconds.
//
// The planner treats a constant and a parameter the same way and never
// looks at the value of a constant replaced here: the only value it reads
// is a LIMIT, and constants after LIMIT, OFFSET and FETCH stay in the
// shape. So the plan of the shape, with each statement's own constants put
// back where the placeholders are, is the plan of that statement. A shape
// is shared only after a check: when it is seen a second time, its plan is
// made, the first statement's constants are put into it, and the result
// must be the plan made for the first statement (the same fields, and SQL
// that PostgreSQL's parser reads as the same tree). Plans with reads by
// condition are never shared, because their condition ids include the
// constants.

// consts is a SQL string split at its constants.
type consts struct {
	shape string   // the SQL with constant i replaced by $first+i
	lits  [][2]int // byte ranges of the constants in the SQL
	first int      // one more than the highest $n in the SQL
}

// maxShapeSQL limits the SQL whose shape is looked up. Longer statements
// (big multi-row inserts) are planned as before.
const maxShapeSQL = 64 << 10

// Kinds of tokens. scanConsts uses them to tell whether a constant is a
// value the planner may see as a placeholder.
const (
	tkEnd     = iota
	tkConst   // a string or number constant that may be replaced
	tkFixed   // a constant that is never replaced: bit strings, dollar quotes, N'', U&''
	tkParam   // $n
	tkWord    // identifier or keyword
	tkQuoted  // "identifier"
	tkOpen    // ( [
	tkClose   // ) ]
	tkComma   // ,
	tkCast    // ::
	tkOp      // operator character
	tkOther   // . ; and anything else
	tkInvalid // could not be read
)

type token struct {
	kind       int
	start, end int
	param      int // tkParam: its number
}

// Words after which a constant is a value in an expression. After any
// other word a constant may be part of the syntax: INTERVAL '1 day', DATE
// '...', LIMIT 10, ORDER BY 1. Those stay in the shape.
var valueWords = map[string]bool{
	"select": true, "where": true, "and": true, "or": true, "not": true,
	"then": true, "else": true, "when": true, "case": true, "like": true,
	"ilike": true, "between": true, "returning": true, "having": true,
	"on": true, "from": true, "for": true, "to": true, "zone": true,
	"escape": true,
}

// Type names that take a modifier in parentheses, like varchar(20) or
// numeric(10, 2). Constants in the modifier stay in the shape: a
// placeholder is not allowed there.
var typeWords = map[string]bool{
	"varchar": true, "char": true, "character": true, "varying": true,
	"numeric": true, "decimal": true, "dec": true, "bit": true, "varbit": true,
	"time": true, "timetz": true, "timestamp": true, "timestamptz": true,
	"interval": true, "float": true, "nchar": true,
}

func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHex(c byte) bool { return isDigit(c) || c|0x20 >= 'a' && c|0x20 <= 'f' }

// scanDigits returns the end of the digits that start at j, with single
// underscores between them (and before the first one, if lead).
func scanDigits(sql string, j int, valid func(byte) bool, lead bool) int {
	start := j
	for j < len(sql) {
		switch {
		case valid(sql[j]):
			j++
		case sql[j] == '_' && j+1 < len(sql) && valid(sql[j+1]) && (j > start || lead):
			j += 2
		default:
			return j
		}
	}
	return j
}

func isOpChar(c byte) bool {
	switch c {
	case '+', '-', '*', '/', '<', '>', '=', '~', '!', '@', '#', '%', '^', '&', '|', '`', '?', ':':
		return true
	}
	return false
}

// lowerWord returns w in lower case if it is short enough to be one of the
// words scanConsts looks for, and "" otherwise. It does not allocate when
// the result is only used as a map key.
func lowerWord(w string, buf *[16]byte) []byte {
	if len(w) > len(buf) {
		return nil
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return buf[:len(w)]
}

// skipQuoted returns the end of a quoted string or identifier that starts
// at i with quote q. A doubled quote stands for one. With backslash, a
// backslash escapes the next byte (E'...' strings).
func skipQuoted(sql string, i int, q byte, backslash bool) (int, bool) {
	for j := i + 1; j < len(sql); j++ {
		switch sql[j] {
		case '\\':
			if backslash {
				j++
			}
		case q:
			if j+1 < len(sql) && sql[j+1] == q {
				j++
				continue
			}
			return j + 1, true
		}
	}
	return 0, false
}

// skipSpace skips white space and comments. Block comments nest. If cm is
// not nil, it gets the byte range of each comment.
func skipSpace(sql string, i int, cm *[][2]int) (int, bool) {
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			end := len(sql)
			if j := strings.IndexAny(sql[i:], "\n\r"); j >= 0 {
				end = i + j
			}
			if cm != nil {
				*cm = append(*cm, [2]int{i, end})
			}
			i = end
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			start, depth := i, 0
			for {
				if i+1 >= len(sql) {
					return 0, false
				}
				if sql[i] == '/' && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && sql[i+1] == '/' {
					depth--
					i += 2
					if depth == 0 {
						if cm != nil {
							*cm = append(*cm, [2]int{start, i})
						}
						break
					}
				} else {
					i++
				}
			}
		default:
			return i, true
		}
	}
	return i, true
}

// nextToken reads the token that starts at or after i. prev is the kind
// of the token before it. cm is passed to skipSpace.
func nextToken(sql string, i, prev int, cm *[][2]int) token {
	i, ok := skipSpace(sql, i, cm)
	if !ok {
		return token{kind: tkInvalid}
	}
	if i >= len(sql) {
		return token{kind: tkEnd, start: i, end: i}
	}
	n := len(sql)
	c := sql[i]
	t := token{start: i}
	quoted := func(at int, q byte, backslash bool, kind int) token {
		end, ok := skipQuoted(sql, at, q, backslash)
		if !ok || q == '"' && end == at+2 { // PostgreSQL rejects ""
			return token{kind: tkInvalid}
		}
		t.end, t.kind = end, kind
		return t
	}
	next := byte(0)
	if i+1 < n {
		next = sql[i+1]
	}
	switch {
	case c == '\'':
		return quoted(i, '\'', false, tkConst)
	case (c == 'e' || c == 'E') && next == '\'':
		return quoted(i+1, '\'', true, tkConst)
	case (c == 'b' || c == 'B' || c == 'x' || c == 'X' || c == 'n' || c == 'N') && next == '\'':
		return quoted(i+1, '\'', false, tkFixed)
	case (c == 'u' || c == 'U') && next == '&' && i+2 < n && sql[i+2] == '\'':
		return quoted(i+2, '\'', false, tkFixed)
	case (c == 'u' || c == 'U') && next == '&' && i+2 < n && sql[i+2] == '"':
		return quoted(i+2, '"', false, tkQuoted)
	case c == '"':
		return quoted(i, '"', false, tkQuoted)
	case isIdentStart(c):
		j := i + 1
		for j < n && isIdentCont(sql[j]) {
			j++
		}
		t.end, t.kind = j, tkWord
		return t
	case isDigit(c) || c == '.' && isDigit(next) && prev != tkWord && prev != tkQuoted && prev != tkClose:
		// PostgreSQL 16 and later: 0x1F, 0o17, 0b101, 1_000, 1.5, .5,
		// 1e10. Junk right after a number is an error.
		j := i
		if c == '0' && (next|0x20 == 'x' || next|0x20 == 'o' || next|0x20 == 'b') {
			valid := isHex
			switch next | 0x20 {
			case 'o':
				valid = func(c byte) bool { return c >= '0' && c <= '7' }
			case 'b':
				valid = func(c byte) bool { return c == '0' || c == '1' }
			}
			j = scanDigits(sql, i+2, valid, true)
			if j == i+2 {
				return token{kind: tkInvalid}
			}
		} else {
			if c != '.' {
				j = scanDigits(sql, i, isDigit, false)
			}
			if j < n && sql[j] == '.' && !(j+1 < n && sql[j+1] == '.') {
				j = scanDigits(sql, j+1, isDigit, false)
			}
			if j < n && sql[j]|0x20 == 'e' {
				k := j + 1
				if k < n && (sql[k] == '+' || sql[k] == '-') {
					k++
				}
				if j = scanDigits(sql, k, isDigit, false); j == k {
					return token{kind: tkInvalid}
				}
			}
		}
		if j < n && isIdentCont(sql[j]) {
			return token{kind: tkInvalid}
		}
		t.end, t.kind = j, tkConst
		return t
	case c == '$':
		if isDigit(next) {
			j := scanDigits(sql, i+1, isDigit, false)
			// -1: too big to be a parameter PostgreSQL accepts.
			t.param = -1
			if v, err := strconv.Atoi(strings.ReplaceAll(sql[i+1:j], "_", "")); err == nil && v <= 1<<20 {
				t.param = v
			}
			t.end, t.kind = j, tkParam
			return t
		}
		// A dollar quoted string: $tag$ ... $tag$.
		j := i + 1
		for j < n && sql[j] != '$' && isIdentCont(sql[j]) && !(j == i+1 && isDigit(sql[j])) {
			j++
		}
		if j >= n || sql[j] != '$' {
			return token{kind: tkInvalid}
		}
		delim := sql[i : j+1]
		k := strings.Index(sql[j+1:], delim)
		if k < 0 {
			return token{kind: tkInvalid}
		}
		t.end, t.kind = j+1+k+len(delim), tkFixed
		return t
	case c == '(' || c == '[':
		t.end, t.kind = i+1, tkOpen
	case c == ')' || c == ']':
		t.end, t.kind = i+1, tkClose
	case c == ',':
		t.end, t.kind = i+1, tkComma
	case c == ':' && next == ':':
		t.end, t.kind = i+2, tkCast
	case isOpChar(c):
		t.end, t.kind = i+1, tkOp
	default:
		t.end, t.kind = i+1, tkOther
	}
	return t
}

// scanConsts finds the constants of sql that its shape replaces. ok is
// false when there are none or sql cannot be read.
func scanConsts(sql string) (consts, bool) {
	var (
		lits      [][2]int
		maxParam  int
		prev      = tkEnd
		prevValue bool // the word before is in valueWords
		prevAs    bool // the word before is AS
		typeNext  bool // the token before is a type name: a ( after it opens a modifier
		stack     []bool
		buf       [16]byte
	)
	for i := 0; ; {
		t := nextToken(sql, i, prev, nil)
		switch t.kind {
		case tkInvalid:
			return consts{}, false
		case tkEnd:
			if len(lits) == 0 {
				return consts{}, false
			}
			return makeShape(sql, lits, maxParam+1), true
		case tkConst:
			inModifier := len(stack) > 0 && stack[len(stack)-1]
			if !inModifier && (prev == tkOpen || prev == tkComma || prev == tkOp || prev == tkWord && prevValue) {
				lits = append(lits, [2]int{t.start, t.end})
			}
		case tkParam:
			if t.param < 0 {
				return consts{}, false
			}
			maxParam = max(maxParam, t.param)
		case tkOpen:
			stack = append(stack, typeNext)
		case tkClose:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
		isType := false
		if t.kind == tkWord {
			w := lowerWord(sql[t.start:t.end], &buf)
			isType = typeWords[string(w)] || prev == tkCast || prev == tkWord && prevAs
			prevValue = valueWords[string(w)]
			prevAs = string(w) == "as"
		}
		typeNext = isType
		prev = t.kind
		i = t.end
	}
}

func makeShape(sql string, lits [][2]int, first int) consts {
	var b strings.Builder
	b.Grow(len(sql) + 4*len(lits))
	last := 0
	for k, l := range lits {
		b.WriteString(sql[last:l[0]])
		if l[0] > 0 && isIdentCont(sql[l[0]-1]) {
			b.WriteByte(' ') // SELECT'x' must not become the name SELECT$1
		}
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(first + k))
		last = l[1]
	}
	b.WriteString(sql[last:])
	return consts{shape: b.String(), lits: lits, first: first}
}

// SplitComments returns sql with each comment replaced by one space, which
// is what PostgreSQL treats a comment as, and the comments in order. It
// returns sql unchanged and no comments when sql cannot be read.
func SplitComments(sql string) (string, []string) {
	var cm [][2]int
	prev := tkEnd
	for i := 0; ; {
		t := nextToken(sql, i, prev, &cm)
		if t.kind == tkInvalid {
			return sql, nil
		}
		if t.kind == tkEnd {
			break
		}
		prev, i = t.kind, t.end
	}
	if len(cm) == 0 {
		return sql, nil
	}
	var b strings.Builder
	b.Grow(len(sql))
	comments := make([]string, len(cm))
	last := 0
	for k, c := range cm {
		b.WriteString(sql[last:c[0]])
		b.WriteByte(' ')
		comments[k] = sql[c[0]:c[1]]
		last = c[1]
	}
	b.WriteString(sql[last:])
	return b.String(), comments
}

// sharedPlan is the plan of a shape, ready to be filled in.
type sharedPlan struct {
	ok   bool
	base *Plan
	same bool     // the plan sends the SQL unchanged
	text []string // base.SQL split at the placeholders
	idx  []int    // the constant that goes after text[i]
	// normalized is Plan.Normalized of every statement with this shape:
	// Normalize replaces each constant with $n, so statements that differ
	// only in their constants give the same text.
	normalized string
}

// shapeEntry is what the cache knows about a shape: the first statement
// seen with it, or, once seen again, its shared plan.
type shapeEntry struct {
	first     string
	firstPlan *Plan
	shared    *sharedPlan
}

// share plans a shape and checks the result against the first statement
// seen with it.
func share(c consts, plan func(string) *Plan, first string, firstPlan *Plan) *sharedPlan {
	s := &sharedPlan{base: plan(c.shape), normalized: firstPlan.Normalized}
	if s.base.SQL == c.shape {
		s.same = true
	} else if !s.split(c.first, len(c.lits)) {
		return s
	}
	fc, ok := scanConsts(first)
	if !ok || fc.shape != c.shape {
		return s
	}
	s.ok = samePlan(s.instance(first, fc), firstPlan)
	return s
}

// split cuts the base plan's SQL at the placeholders $first ... $first+n-1.
func (s *sharedPlan) split(first, n int) bool {
	sql := s.base.SQL
	last := 0
	prev := tkEnd
	for i := 0; ; {
		t := nextToken(sql, i, prev, nil)
		switch t.kind {
		case tkInvalid:
			return false
		case tkEnd:
			s.text = append(s.text, sql[last:])
			return true
		case tkParam:
			if t.param >= first {
				if t.param >= first+n {
					return false
				}
				s.text = append(s.text, sql[last:t.start])
				s.idx = append(s.idx, t.param-first)
				last = t.end
			}
		}
		prev = t.kind
		i = t.end
	}
}

// instance is the plan of sql, whose constants are c.
func (s *sharedPlan) instance(sql string, c consts) *Plan {
	p := *s.base
	if s.same {
		p.SQL = sql
	} else {
		size := 0
		for _, t := range s.text {
			size += len(t)
		}
		for _, k := range s.idx {
			size += c.lits[k][1] - c.lits[k][0]
		}
		var b strings.Builder
		b.Grow(size)
		for i, k := range s.idx {
			b.WriteString(s.text[i])
			b.WriteString(sql[c.lits[k][0]:c.lits[k][1]])
		}
		b.WriteString(s.text[len(s.text)-1])
		p.SQL = b.String()
	}
	p.Normalized = ""
	if p.Watched {
		p.Normalized = s.normalized
	}
	return &p
}

// samePlan reports whether two plans of one statement are the same. Their
// SQL may differ in spacing and in how a constant is written. Plans with
// reads by condition are never the same: they are not shared.
func samePlan(a, b *Plan) bool {
	if a.Kind != b.Kind || a.Hidden != b.Hidden || a.Name != b.Name || a.Reason != b.Reason ||
		a.SetsIsolation != b.SetsIsolation || a.Watched != b.Watched || a.Snap != b.Snap ||
		a.Normalized != b.Normalized || len(a.Preds) > 0 || len(b.Preds) > 0 ||
		a.Insert != b.Insert || a.MayCheck != b.MayCheck || len(a.Checks) > 0 || len(b.Checks) > 0 ||
		len(a.Groups) != len(b.Groups) || len(a.WriteLists) != len(b.WriteLists) {
		return false
	}
	for i := range a.Groups {
		if a.Groups[i] != b.Groups[i] {
			return false
		}
	}
	for i := range a.WriteLists {
		if a.WriteLists[i] != b.WriteLists[i] {
			return false
		}
	}
	return a.SQL == b.SQL || sameTree(a.SQL, b.SQL)
}

var locations = regexp.MustCompile(`"(location|stmt_location|stmt_len)":-?\d+,?`)

// sameTree reports whether PostgreSQL's parser reads a and b as the same
// statements, apart from where each part is in the text.
func sameTree(a, b string) bool {
	ta, err := pg_query.ParseToJSON(a)
	if err != nil {
		return false
	}
	tb, err := pg_query.ParseToJSON(b)
	if err != nil {
		return false
	}
	return locations.ReplaceAllString(ta, "") == locations.ReplaceAllString(tb, "")
}
