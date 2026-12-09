package proxy

import (
	"strings"
	"testing"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

// scannerSplit is splitComments as it was written with PostgreSQL's own
// scanner. The faster one must give the same result.
func scannerSplit(sql string) (string, []string, bool) {
	res, err := pg_query.Scan(sql)
	if err != nil {
		return "", nil, false
	}
	var out []byte
	var comments []string
	last := 0
	for _, tok := range res.Tokens {
		if tok.Token != pg_query.Token_C_COMMENT && tok.Token != pg_query.Token_SQL_COMMENT {
			continue
		}
		start, end := int(tok.Start), int(tok.End)
		out = append(out, sql[last:start]...)
		out = append(out, ' ')
		comments = append(comments, sql[start:end])
		last = end
	}
	if comments == nil {
		return sql, nil, true
	}
	return string(append(out, sql[last:]...)), comments, true
}

var commentCases = []string{
	"SELECT 1 /*traceparent='00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01'*/",
	"SELECT '/* not a comment */', \"-- nor this\" FROM t -- this one\nWHERE x = 1",
	"SELECT $$ /* in a dollar quote */ $$, $a$ -- $a$ /* outer /* nested */ still */",
	"SELECT E'\\' /* in a string */', 'it''s' --",
	"SELECT a--b\r\n, c+/*x*/d",
	"/* only */",
	"-- first\n-- second\nSELECT 1",
	"SELECT 1 /* no end",
}

func TestCommentsMatchScanner(t *testing.T) {
	for _, sql := range commentCases {
		checkComments(t, sql)
	}
}

func FuzzComments(f *testing.F) {
	for _, sql := range commentCases {
		f.Add(sql)
	}
	f.Fuzz(checkComments)
}

func checkComments(t *testing.T, sql string) {
	if strings.IndexByte(sql, 0) >= 0 {
		return // the protocol ends SQL at a NUL byte, so it never has one
	}
	gotSQL, got := splitComments(sql)
	wantSQL, want, ok := scannerSplit(sql)
	if !ok {
		// PostgreSQL rejects it. Whatever is removed, the error outside
		// the comments stays, so the planner rejects it too and the
		// statement is sent unchanged.
		return
	}
	if got == nil && want != nil {
		// Left alone: conservative, but only for SQL PostgreSQL would
		// reject anyway.
		if _, err := pg_query.Parse(sql); err == nil {
			t.Fatalf("%q: comments %q not found", sql, want)
		}
		return
	}
	if gotSQL != wantSQL || len(got) != len(want) {
		t.Fatalf("%q:\n got %q %q\nwant %q %q", sql, gotSQL, got, wantSQL, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%q: comment %d is %q, want %q", sql, i, got[i], want[i])
		}
	}
}
