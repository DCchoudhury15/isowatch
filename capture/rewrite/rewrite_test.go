package rewrite

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

var hiddenAlias = regexp.MustCompile(` AS __isowatch_\d+`)

type fakeCatalog map[string]*Table

func (f fakeCatalog) Lookup(schema, name string) (*Table, bool) {
	if schema == "" {
		for _, t := range f {
			if t.Name == name && t.Unqualified {
				return t, true
			}
		}
		return nil, false
	}
	t, ok := f[schema+"."+name]
	return t, ok
}

var cat = fakeCatalog{
	"public.accounts": {Schema: "public", Name: "accounts", PK: []string{"id"}, Unqualified: true},
	"public.seats":    {Schema: "public", Name: "seats", PK: []string{"show_id", "seat_no"}, Unqualified: true},
	"billing.ledger":  {Schema: "billing", Name: "ledger", PK: []string{"id"}},
}

func TestPlans(t *testing.T) {
	cases := []struct {
		name   string
		sql    string
		kind   Kind
		want   string // expected rewritten SQL ("" to skip the check)
		hidden int
	}{
		{"simple select", "SELECT balance FROM accounts WHERE id = $1", Read,
			"SELECT balance, accounts.xmin::text, accounts.id::text FROM accounts WHERE id = $1", 2},
		{"alias and lock", "SELECT a.balance FROM accounts a WHERE a.id = $1 FOR UPDATE", Read,
			"SELECT a.balance, a.xmin::text, a.id::text FROM accounts a WHERE a.id = $1 FOR UPDATE", 2},
		{"star", "SELECT * FROM accounts", Read,
			"SELECT *, accounts.xmin::text, accounts.id::text FROM accounts", 2},
		{"composite key", "SELECT taken FROM seats WHERE show_id = 1", Read,
			"SELECT taken, seats.xmin::text, seats.show_id::text, seats.seat_no::text FROM seats WHERE show_id = 1", 3},
		{"join two watched", "SELECT a.id FROM accounts a JOIN seats s ON s.show_id = a.id", Read, "", 5},
		{"join with unwatched", "SELECT a.id FROM accounts a JOIN users u ON u.id = a.id", Read, "", 2},
		{"schema qualified", "SELECT id FROM billing.ledger", Read,
			"SELECT id, ledger.xmin::text, ledger.id::text FROM billing.ledger", 2},
		{"unqualified not allowed", "SELECT id FROM ledger", Untracked, "", 0},
		{"aggregate", "SELECT count(*) FROM accounts", AggRead,
			"SELECT count(*), (SELECT COALESCE(json_agg(json_build_array(accounts.xmin::text, accounts.id::text)), '[]'::pg_catalog.json) FROM accounts)::text, pg_current_snapshot()::text FROM accounts", 2},
		{"aggregate with where and alias", "SELECT sum(balance) FROM accounts a WHERE a.id > $1", AggRead,
			"SELECT sum(balance), (SELECT COALESCE(json_agg(json_build_array(a.xmin::text, a.id::text)), '[]'::pg_catalog.json) FROM accounts a WHERE a.id > $1)::text, pg_current_snapshot()::text FROM accounts a WHERE a.id > $1", 2},
		{"aggregate composite key", "SELECT count(*) FROM seats WHERE show_id = 1", AggRead,
			"SELECT count(*), (SELECT COALESCE(json_agg(json_build_array(seats.xmin::text, seats.show_id::text, seats.seat_no::text)), '[]'::pg_catalog.json) FROM seats WHERE show_id = 1)::text, pg_current_snapshot()::text FROM seats WHERE show_id = 1", 2},
		{"aggregate with filter", "SELECT count(*) FILTER (WHERE balance > 0) FROM accounts", Untracked, "", 0},
		{"aggregate over a join", "SELECT count(*) FROM accounts a JOIN seats s ON s.show_id = a.id", AggRead,
			"SELECT count(*), (SELECT COALESCE(json_agg(json_build_array(s.xmin::text, s.show_id::text, s.seat_no::text)), '[]'::pg_catalog.json) FROM seats s)::text, " +
				"(SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT a.xmin::text AS c0, a.id::text AS c1 FROM seats s, accounts a WHERE s.show_id = a.id) _isowatch_rows)::text, " +
				"pg_current_snapshot()::text FROM accounts a JOIN seats s ON s.show_id = a.id", 3},
		{"aggregate over an outer join", "SELECT count(*) FROM accounts a LEFT JOIN seats s ON s.show_id = a.id", AggRead,
			"SELECT count(*), (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT a.xmin::text AS c0, a.id::text AS c1 FROM accounts a LEFT JOIN seats s ON s.show_id = a.id) _isowatch_rows)::text, (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1, _isowatch_rows.c2)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT s.xmin::text AS c0, s.show_id::text AS c1, s.seat_no::text AS c2 FROM accounts a LEFT JOIN seats s ON s.show_id = a.id) _isowatch_rows)::text FROM accounts a LEFT JOIN seats s ON s.show_id = a.id", 2},
		{"aggregate over a join with no join condition", "SELECT count(*) FROM accounts a, seats s WHERE a.id = 1", AggRead,
			"SELECT count(*), (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT a.xmin::text AS c0, a.id::text AS c1 FROM accounts a, seats s WHERE a.id = 1) _isowatch_rows)::text, (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1, _isowatch_rows.c2)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT s.xmin::text AS c0, s.show_id::text AS c1, s.seat_no::text AS c2 FROM accounts a, seats s WHERE a.id = 1) _isowatch_rows)::text FROM accounts a, seats s WHERE a.id = 1", 2},
		{"aggregate over three tables", "SELECT count(*) FROM accounts a JOIN seats s ON s.show_id = a.id JOIN seats t ON t.show_id = a.id", AggRead,
			"SELECT count(*), (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT a.xmin::text AS c0, a.id::text AS c1 FROM accounts a JOIN seats s ON s.show_id = a.id JOIN seats t ON t.show_id = a.id) _isowatch_rows)::text, (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1, _isowatch_rows.c2)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT s.xmin::text AS c0, s.show_id::text AS c1, s.seat_no::text AS c2 FROM accounts a JOIN seats s ON s.show_id = a.id JOIN seats t ON t.show_id = a.id) _isowatch_rows)::text, (SELECT COALESCE(json_agg(json_build_array(_isowatch_rows.c0, _isowatch_rows.c1, _isowatch_rows.c2)), '[]'::pg_catalog.json) FROM (SELECT DISTINCT t.xmin::text AS c0, t.show_id::text AS c1, t.seat_no::text AS c2 FROM accounts a JOIN seats s ON s.show_id = a.id JOIN seats t ON t.show_id = a.id) _isowatch_rows)::text FROM accounts a JOIN seats s ON s.show_id = a.id JOIN seats t ON t.show_id = a.id", 3},
		{"aggregate with volatile where", "SELECT count(*) FROM accounts WHERE random() < 0.5", Untracked, "", 0},
		{"aggregate not watched", "SELECT count(*) FROM users", Untracked, "", 0},
		{"aggregate grouped", "SELECT count(*) FROM accounts GROUP BY id", AggRead,
			"SELECT count(*), CASE WHEN row_number() OVER () = 1 THEN (SELECT COALESCE(json_agg(json_build_array(accounts.xmin::text, accounts.id::text)), '[]'::pg_catalog.json) FROM accounts)::text END, CASE WHEN row_number() OVER () = 1 THEN pg_current_snapshot()::text END FROM accounts GROUP BY id", 2},
		{"group by with limit", "SELECT count(*) FROM accounts GROUP BY id LIMIT 3", Untracked, "", 0},
		{"group by with distinct", "SELECT DISTINCT count(*) FROM accounts GROUP BY id", Untracked, "", 0},
		{"window", "SELECT id, rank() OVER (ORDER BY balance) FROM accounts", Untracked, "", 0},
		{"group by", "SELECT id FROM accounts GROUP BY id", AggRead,
			"SELECT id, CASE WHEN row_number() OVER () = 1 THEN (SELECT COALESCE(json_agg(json_build_array(accounts.xmin::text, accounts.id::text)), '[]'::pg_catalog.json) FROM accounts)::text END, CASE WHEN row_number() OVER () = 1 THEN pg_current_snapshot()::text END FROM accounts GROUP BY id", 2},
		{"distinct", "SELECT DISTINCT id FROM accounts", Untracked, "", 0},
		{"union", "SELECT id FROM accounts UNION SELECT id FROM accounts", Untracked, "", 0},
		{"with", "WITH x AS (SELECT 1) SELECT id FROM accounts", Read, "WITH x AS (SELECT 1) SELECT id, accounts.xmin::text, accounts.id::text FROM accounts", 2},
		{"with only reading itself", "WITH x AS (SELECT id FROM accounts) SELECT * FROM x", Untracked, "", 0},
		{"with recursive", "WITH RECURSIVE x AS (SELECT 1) SELECT id FROM accounts", Untracked, "", 0},
		{"not watched", "SELECT id FROM users", Untracked, "", 0},
		{"no from", "SELECT 1", Untracked, "", 0},
		{"same table twice", "SELECT 1 FROM accounts a, accounts a", Untracked, "", 0},
		{"subquery only", "SELECT * FROM (SELECT id FROM accounts) s", Untracked, "", 0},

		{"update", "UPDATE accounts SET balance = $1 WHERE id = $2", Write,
			"UPDATE accounts SET balance = $1 WHERE id = $2 RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text", 4},
		{"update keeps user returning", "UPDATE accounts SET balance = balance + 1 WHERE id = 1 RETURNING balance", Write,
			"UPDATE accounts SET balance = balance + 1 WHERE id = 1 RETURNING balance, old.xmin::text, old.id::text, new.xmin::text, new.id::text", 4},
		{"delete", "DELETE FROM accounts WHERE id = 1", Write,
			"DELETE FROM accounts WHERE id = 1 RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text", 4},
		{"insert", "INSERT INTO accounts (id, balance) VALUES (1, 2)", Write,
			"INSERT INTO accounts (id, balance) VALUES (1, 2) RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text", 4},
		{"upsert", "INSERT INTO accounts (id, balance) VALUES (1, 2) ON CONFLICT (id) DO UPDATE SET balance = excluded.balance", Write, "", 4},
		{"update alias old", "UPDATE accounts old SET balance = 1", Untracked, "", 0},
		{"update not watched", "UPDATE users SET name = 'x'", Untracked, "", 0},
		{"merge", "MERGE INTO accounts a USING users u ON a.id = u.id WHEN MATCHED THEN UPDATE SET balance = 0", Write,
			"MERGE INTO accounts a USING users u ON a.id = u.id WHEN MATCHED THEN UPDATE SET balance = 0 RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text", 4},
		{"merge keeps user returning", "MERGE INTO accounts a USING (VALUES (1, 5)) s (id, n) ON a.id = s.id WHEN MATCHED THEN UPDATE SET balance = a.balance + s.n WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.n) RETURNING merge_action(), a.balance", Write,
			"MERGE INTO accounts a USING (VALUES (1, 5)) s(id, n) ON a.id = s.id WHEN MATCHED THEN UPDATE SET balance = a.balance + s.n WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.n) RETURNING merge_action() , a.balance, old.xmin::text, old.id::text, new.xmin::text, new.id::text", 4},
		{"merge source named old", "MERGE INTO accounts a USING (SELECT 1 AS id) old ON a.id = old.id WHEN MATCHED THEN DELETE", Untracked, "", 0},
		{"merge target named new", "MERGE INTO accounts new USING users u ON new.id = u.id WHEN MATCHED THEN DELETE", Untracked, "", 0},
		{"merge not watched", "MERGE INTO users u USING accounts a ON a.id = u.id WHEN MATCHED THEN DELETE", Untracked, "", 0},
		{"update from a join named old", "UPDATE accounts SET balance = 0 FROM (users u JOIN users v ON u.id = v.id) old WHERE accounts.id = old.id", Untracked, "", 0},

		{"savepoint", "SAVEPOINT sp1", Savepoint, "", 0},
		{"release", "RELEASE SAVEPOINT sp1", Release, "", 0},
		{"rollback to", "ROLLBACK TO SAVEPOINT sp1", RollbackTo, "", 0},
		{"commit forbidden", "COMMIT", Forbidden, "", 0},
		{"begin forbidden", "BEGIN", Forbidden, "", 0},

		{"two statements", "SELECT 1; SELECT 2", Untracked, "", 0},
		// "@" is the absolute value operator, so this is valid SQL. The capture
		// layer expands pgx named arguments before planning anyway.
		{"at sign is an operator", "SELECT * FROM accounts WHERE id = @id", Read, "", 2},
		{"ddl", "CREATE INDEX ON accounts (balance)", Untracked, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Make(c.sql, cat)
			if p.Kind != c.kind {
				t.Fatalf("kind = %v (reason %q), want %v", p.Kind, p.Reason, c.kind)
			}
			if p.Hidden != c.hidden {
				t.Fatalf("hidden = %d, want %d", p.Hidden, c.hidden)
			}
			if got := hiddenAlias.ReplaceAllString(p.SQL, ""); c.want != "" && got != c.want {
				t.Fatalf("sql:\n got  %s\n want %s", got, c.want)
			}
			if p.Kind == Untracked && p.SQL != c.sql {
				t.Fatalf("untracked statements must run unchanged, got %q", p.SQL)
			}
		})
	}
}

func TestSavepointNameIsLowercased(t *testing.T) {
	if p := Make(`SAVEPOINT Sp_One`, cat); p.Name != "sp_one" {
		t.Fatalf("got %q", p.Name)
	}
}

func TestNormalizeRemovesLiterals(t *testing.T) {
	n := Normalize("SELECT * FROM accounts WHERE email = 'a@b.c' AND id = 42")
	if strings.Contains(n, "a@b.c") || strings.Contains(n, "42") {
		t.Fatalf("literals leaked: %s", n)
	}
}

func TestSetTransactionIsDetected(t *testing.T) {
	for _, q := range []string{
		"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE",
		"SET transaction_isolation = 'serializable'",
		"SET LOCAL transaction_isolation TO 'repeatable read'",
	} {
		if p := Make(q, cat); !p.SetsIsolation {
			t.Errorf("%q: SetsIsolation should be true", q)
		}
	}
	if p := Make("SET search_path = public", cat); p.SetsIsolation {
		t.Error("search_path is not isolation")
	}
}

func TestHiddenColumnsHaveUniqueNames(t *testing.T) {
	p := Make("SELECT * FROM accounts ORDER BY id", cat)
	want := "SELECT *, accounts.xmin::text AS __isowatch_0, accounts.id::text AS __isowatch_1 FROM accounts ORDER BY id"
	if p.SQL != want {
		t.Fatalf("got  %s\nwant %s", p.SQL, want)
	}
}

// With MaxAggRows, the hidden list of an aggregate is picked by an inner
// query with LIMIT, so PostgreSQL stops early. The aggregate itself is not
// changed.
func TestAggregateCap(t *testing.T) {
	p := MakeWith("SELECT count(*) FROM accounts WHERE balance > $1", cat, Options{MaxAggRows: 3})
	want := "SELECT count(*), (SELECT COALESCE(json_agg(_isowatch_rows.r), '[]'::pg_catalog.json) FROM (SELECT json_build_array(accounts.xmin::text, accounts.id::text) AS r FROM accounts WHERE balance > $1 LIMIT 3) _isowatch_rows)::text AS __isowatch_0, pg_current_snapshot()::text AS __isowatch_1 FROM accounts WHERE balance > $1"
	if p.Kind != AggRead || p.Hidden != 2 || p.SQL != want {
		t.Fatalf("got kind %v hidden %d\n %s\nwant\n %s", p.Kind, p.Hidden, p.SQL, want)
	}
	if p := MakeWith("SELECT count(*) FROM accounts", cat, Options{}); strings.Contains(p.SQL, "LIMIT") {
		t.Fatalf("no cap asked, got %s", p.SQL)
	}
}

// Tables for the condition tests, with their columns, like Gitea's.
var condCat = fakeCatalog{
	"public.issue":       {Schema: "public", Name: "issue", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "num_comments", "is_closed"}},
	"public.comment":     {Schema: "public", Name: "comment", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "issue_id", "type", "created"}},
	"public.notes":       {Schema: "public", Name: "notes", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "owner"}, RowSecurity: true},
	"public.nocols":      {Schema: "public", Name: "nocols", PK: []string{"id"}, Unqualified: true},
	"public.label":       {Schema: "public", Name: "label", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "num_issues", "num_closed_issues"}},
	"public.issue_label": {Schema: "public", Name: "issue_label", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "issue_id", "label_id"}},
}

// The condition of Gitea's label counts. The join's condition on
// issue_label has the same text as the plain count's, so either one's
// rows show which rows match the other.
const labelCond = "SELECT 1 FROM public.issue_label WHERE label_id = $1"

// An aggregate subquery in an UPDATE becomes a read by condition when it
// means the same rows in every session; otherwise the UPDATE is tracked
// as a plain write, as before.
func TestConditions(t *testing.T) {
	cases := []struct {
		name   string
		sql    string
		text   []string // condition texts, in order; "" means the rows are kept but not as a condition
		params [][]int
		hidden int
	}{
		{"gitea comment count",
			`UPDATE "issue" SET "num_comments"=(SELECT count(*) FROM "comment" WHERE "issue_id"=$1 AND "type" IN ($2,$3)) WHERE "id"=$4`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = $1 AND type IN ($2, $3)"}, [][]int{{1, 2, 3}}, 6},
		{"parameters numbered in order",
			`UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE type = $3 AND issue_id = $1) WHERE id = $1`,
			[]string{"SELECT 1 FROM public.comment WHERE type = $1 AND issue_id = $2"}, [][]int{{3, 1}}, 6},
		{"qualified by its own alias",
			`UPDATE issue SET num_comments = (SELECT count(*) FROM comment c WHERE c.issue_id = 5) WHERE id = 5`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = 5"}, [][]int{nil}, 6},
		{"inside an expression",
			`UPDATE issue SET num_comments = coalesce((SELECT max(id) FROM comment WHERE issue_id = $1), 0) + 1 WHERE id = $1`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = $1"}, [][]int{{1}}, 6},
		{"two subqueries",
			`UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = $1), is_closed = (SELECT count(*) FROM comment WHERE issue_id = $1 AND type = 2) > 0 WHERE id = $1`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = $1", "SELECT 1 FROM public.comment WHERE issue_id = $1 AND type = 2"}, [][]int{{1}, {1}}, 7},
		{"in a delete condition",
			`DELETE FROM issue WHERE id = $1 AND (SELECT count(*) FROM comment WHERE issue_id = $1) = 0`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = $1"}, [][]int{{1}}, 6},
		{"insert guarded by not exists",
			`INSERT INTO comment (issue_id, type) SELECT $1, $2 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = $1 AND type = $2)`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = $1 AND type = $2"}, [][]int{{1, 2}}, 6},
		{"not exists with an alias and LIMIT 1, among other conditions",
			`INSERT INTO comment (issue_id) SELECT $1 WHERE $2 > 0 AND NOT EXISTS (SELECT id FROM comment c WHERE c.issue_id = $1 LIMIT 1)`,
			[]string{"SELECT 1 FROM public.comment WHERE issue_id = $1"}, [][]int{{1}}, 6},
		{"not exists on another table",
			`INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM issue WHERE id = $1 AND is_closed)`,
			[]string{"SELECT 1 FROM public.issue WHERE id = $1 AND is_closed"}, [][]int{{1}}, 6},
		{"not exists without a condition",
			`INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment)`,
			[]string{"SELECT 1 FROM public.comment"}, [][]int{nil}, 6},
		{"not exists under OR", `INSERT INTO comment (issue_id) SELECT $1 WHERE $2 OR NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = $1)`, nil, nil, 4},
		{"exists", `INSERT INTO comment (issue_id) SELECT $1 WHERE EXISTS (SELECT 1 FROM comment WHERE issue_id = $1)`, nil, nil, 4},
		{"not exists correlated", `INSERT INTO comment (issue_id) SELECT i.id FROM issue i WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = i.id)`, nil, nil, 4},
		{"not exists LIMIT 0", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = $1 LIMIT 0)`, nil, nil, 4},
		{"not exists OFFSET", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = $1 OFFSET 1)`, nil, nil, 4},
		{"not exists now", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE created > now())`, nil, nil, 4},
		{"not exists row security", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM notes WHERE owner = $1)`, nil, nil, 4},
		{"not exists two tables", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment, issue WHERE comment.issue_id = issue.id)`, nil, nil, 4},
		{"not exists two tables, condition on one", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment, issue WHERE comment.issue_id = $1)`, nil, nil, 4},
		{"not exists correlated by a bare outer column", `INSERT INTO comment (issue_id) SELECT num_comments FROM issue WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = num_comments)`, nil, nil, 4},
		{"not exists locking", `INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = $1 FOR UPDATE)`, nil, nil, 4},
		{"insert values", `INSERT INTO comment (issue_id) VALUES ($1)`, nil, nil, 4},
		{"correlated by name", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE comment.issue_id = issue.id) WHERE id = $1`, nil, nil, 4},
		{"correlated by a bare outer column", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = num_comments) WHERE id = $1`, nil, nil, 4},
		{"columns not known", `UPDATE issue SET num_comments = (SELECT count(*) FROM nocols WHERE id > 1) WHERE id = $1`, nil, nil, 4},
		{"now", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE created > now()) WHERE id = $1`, nil, nil, 4},
		{"current_date", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE created > CURRENT_DATE) WHERE id = $1`, nil, nil, 4},
		{"date cast", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE created > 'today'::date) WHERE id = $1`, nil, nil, 4},
		{"nested subquery", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id IN (SELECT id FROM issue)) WHERE id = $1`, nil, nil, 4},
		{"row level security", `UPDATE issue SET num_comments = (SELECT count(*) FROM notes WHERE owner = $1) WHERE id = $1`, nil, nil, 4},
		{"not an aggregate", `UPDATE issue SET num_comments = (SELECT type FROM comment WHERE id = $1) WHERE id = $1`, nil, nil, 4},
		{"limit", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = $1 LIMIT 1) WHERE id = $1`, nil, nil, 4},
		{"unknown function", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE my_func(type)) WHERE id = $1`, nil, nil, 4},
		{"immutable function", `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE lower(type) = $2) WHERE id = $1`,
			[]string{"SELECT 1 FROM public.comment WHERE lower(type) = $1"}, [][]int{{2}}, 6},

		{"gitea closed issues of a label",
			`UPDATE "label" SET "num_closed_issues"=(SELECT count(*) FROM "issue_label" INNER JOIN "issue" ON issue_label.issue_id = issue.id WHERE "issue"."is_closed"=$1 AND "issue_label"."label_id"=$2) WHERE "id"=$3`,
			[]string{labelCond, ""}, [][]int{{2}, nil}, 7},
		{"gitea label counts",
			`UPDATE label SET num_issues = (SELECT count(*) FROM issue_label WHERE label_id = $1), num_closed_issues = (SELECT count(*) FROM issue_label INNER JOIN issue ON issue_label.issue_id = issue.id WHERE issue_label.label_id = $2 AND issue.is_closed = $3) WHERE id = $4`,
			[]string{labelCond, labelCond, ""}, [][]int{{1}, {2}, nil}, 8},
		{"join written the other way round",
			`UPDATE label SET num_closed_issues = (SELECT count(*) FROM issue JOIN issue_label ON issue.id = issue_label.issue_id WHERE issue.is_closed AND issue_label.label_id = $1) WHERE id = $1`,
			[]string{labelCond, ""}, [][]int{{1}, nil}, 7},
		{"join with aliases and bare names",
			`UPDATE label SET num_closed_issues = (SELECT count(*) FROM issue_label il, issue i WHERE il.issue_id = i.id AND label_id = $1 AND is_closed) WHERE id = $1`,
			[]string{labelCond, ""}, [][]int{{1}, nil}, 7},
		{"join pinned by a value",
			`UPDATE label SET num_issues = (SELECT count(*) FROM comment JOIN issue_label ON comment.issue_id = issue_label.issue_id WHERE issue_label.label_id = $1) WHERE id = $1`,
			[]string{labelCond, ""}, [][]int{{1}, nil}, 7},
		{"join filtered on the joined table",
			`UPDATE label SET num_issues = (SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE issue.is_closed = $1) WHERE id = $2`,
			[]string{"SELECT 1 FROM public.issue WHERE is_closed = $1", ""}, [][]int{{1}, nil}, 7},
		{"join with now on the other table",
			`UPDATE issue SET num_comments = (SELECT count(*) FROM comment JOIN issue_label ON comment.issue_id = issue_label.issue_id WHERE issue_label.label_id = $1 AND comment.created > now()) WHERE id = $1`,
			[]string{labelCond, ""}, [][]int{{1}, nil}, 7},
		{"join with now on the driving table", `UPDATE label SET num_issues = (SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE issue_label.label_id = $1 AND issue_label.id > extract(epoch from now())) WHERE id = $1`, nil, nil, 4},
		{"join with an ambiguous bare name", `UPDATE label SET num_issues = (SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE id = $1) WHERE id = $1`, nil, nil, 4},
		{"join correlated with the outer table", `UPDATE label SET num_issues = (SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE issue_label.label_id = label.id) WHERE id = $1`, nil, nil, 4},
		{"join with a bare outer column", `UPDATE label SET num_issues = (SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE issue_label.label_id = num_closed_issues) WHERE id = $1`, nil, nil, 4},
		{"left join", `UPDATE label SET num_issues = (SELECT count(*) FROM issue_label LEFT JOIN issue ON issue_label.issue_id = issue.id WHERE issue_label.label_id = $1) WHERE id = $1`, nil, nil, 4},
		{"join using", `UPDATE label SET num_issues = (SELECT count(*) FROM issue_label JOIN comment USING (issue_id) WHERE issue_label.label_id = $1) WHERE id = $1`, nil, nil, 4},
		{"join with row level security", `UPDATE label SET num_issues = (SELECT count(*) FROM notes JOIN issue_label ON notes.id = issue_label.issue_id WHERE notes.owner = $1) WHERE id = $1`, nil, nil, 4},

		{"select count", `SELECT count(*) FROM comment WHERE issue_id = $1`, []string{"SELECT 1 FROM public.comment WHERE issue_id = $1"}, [][]int{{1}}, 2},
		{"select count with now", `SELECT count(*) FROM comment WHERE created > now()`, []string{""}, [][]int{nil}, 1},
		{"select count with row level security", `SELECT count(*) FROM notes`, []string{""}, [][]int{nil}, 1},
		{"select count of all rows", `SELECT count(*) FROM comment`, []string{"SELECT 1 FROM public.comment"}, [][]int{nil}, 2},
		{"select count over a join", `SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE label_id = $1 AND is_closed`,
			[]string{labelCond, ""}, [][]int{{1}, nil}, 3},
		{"select count over a join with now", `SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id WHERE label_id = $1 AND issue_label.id > extract(epoch from now())`,
			[]string{"", ""}, [][]int{nil, nil}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Make(c.sql, condCat)
			if p.Kind != Write && p.Kind != AggRead {
				t.Fatalf("kind = %v (reason %q)", p.Kind, p.Reason)
			}
			if p.Hidden != c.hidden {
				t.Fatalf("hidden = %d, want %d\n%s", p.Hidden, c.hidden, p.SQL)
			}
			if len(p.Preds) != len(c.text) {
				t.Fatalf("%d conditions, want %d\n%s", len(p.Preds), len(c.text), p.SQL)
			}
			snap := false
			for i, pr := range p.Preds {
				if pr.Text != c.text[i] {
					t.Fatalf("condition %d:\n got  %q\n want %q", i, pr.Text, c.text[i])
				}
				if fmt.Sprint(pr.Params) != fmt.Sprint(c.params[i]) {
					t.Fatalf("condition %d params %v, want %v", i, pr.Params, c.params[i])
				}
				if !strings.Contains(p.SQL, hiddenName(pr.Col)) {
					t.Fatalf("no column %s in %s", hiddenName(pr.Col), p.SQL)
				}
				snap = snap || pr.Text != ""
			}
			if snap != (p.Snap > 0) {
				t.Fatalf("snap column %d, conditions %v", p.Snap, c.text)
			}
			if p.Snap > 0 && !strings.Contains(p.SQL, "pg_current_snapshot()::text AS "+hiddenName(p.Snap-1)) {
				t.Fatalf("snapshot is not column %d: %s", p.Snap-1, p.SQL)
			}
		})
	}
}

// The rows of the subquery are listed by a copy of it in RETURNING, so
// they come from the same snapshot as the value the UPDATE wrote.
func TestConditionSQL(t *testing.T) {
	p := Make(`UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = $1) WHERE id = $1`, condCat)
	want := "UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = $1) WHERE id = $1 RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text, " +
		"(SELECT COALESCE(json_agg(json_build_array(comment.xmin::text, comment.id::text)), '[]'::pg_catalog.json) FROM comment WHERE issue_id = $1)::text, pg_current_snapshot()::text"
	if got := hiddenAlias.ReplaceAllString(p.SQL, ""); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// An insert guarded by NOT EXISTS lists the new row when it matches the
// condition, evaluated on new.* in RETURNING.
func TestNotExistsSQL(t *testing.T) {
	p := Make(`INSERT INTO comment (issue_id, type) SELECT $1, $2 WHERE NOT EXISTS (SELECT 1 FROM comment c WHERE c.issue_id = $1 AND type = $2)`, condCat)
	want := "INSERT INTO comment (issue_id, type) SELECT $1, $2 WHERE NOT EXISTS (SELECT 1 FROM comment c WHERE c.issue_id = $1 AND type = $2) " +
		"RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text, " +
		"CASE WHEN new.issue_id = $1 AND new.type = $2 THEN json_build_array(json_build_array(new.xmin::text, new.id::text))::text ELSE '[]' END, pg_current_snapshot()::text"
	if got := hiddenAlias.ReplaceAllString(p.SQL, ""); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	// Without a condition, every row matches.
	p = Make(`INSERT INTO comment (issue_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM comment)`, condCat)
	if !strings.Contains(p.SQL, "CASE WHEN true THEN json_build_array(json_build_array(new.xmin::text, new.id::text))::text ELSE '[]' END") {
		t.Fatalf("no own row without a condition: %s", p.SQL)
	}
}

// Writes inside WITH get the usual hidden RETURNING columns, and the main
// query lists them. Anything that would show the hidden columns to the
// app, or a name that means a WITH query and not a table, is left alone.
func TestWritesInWith(t *testing.T) {
	cases := []struct {
		name   string
		sql    string
		kind   Kind
		writes []string // tables of the write lists, in order
		want   string   // the SQL, hidden aliases taken out; "" to skip
	}{
		{"listmonk insert subscriber",
			`WITH sub AS (INSERT INTO accounts (id, balance) VALUES ($1, 0) RETURNING id), s2 AS (INSERT INTO seats (show_id, seat_no) VALUES ((SELECT id FROM sub), 1)) SELECT id FROM sub`,
			AggRead, []string{"accounts", "seats"},
			"WITH sub AS (INSERT INTO accounts (id, balance) VALUES ($1, 0) RETURNING id, old.xmin::text, old.id::text, new.xmin::text, new.id::text), " +
				"s2 AS (INSERT INTO seats (show_id, seat_no) VALUES ((SELECT id FROM sub), 1) RETURNING old.xmin::text, old.show_id::text, old.seat_no::text, new.xmin::text, new.show_id::text, new.seat_no::text) " +
				"SELECT id, CASE WHEN row_number() OVER () = 1 THEN (SELECT COALESCE(json_agg(json_build_array(_isowatch_w.__isowatch_0, _isowatch_w.__isowatch_1, _isowatch_w.__isowatch_2, _isowatch_w.__isowatch_3)), '[]'::pg_catalog.json) FROM sub _isowatch_w)::text END, " +
				"CASE WHEN row_number() OVER () = 1 THEN (SELECT COALESCE(json_agg(json_build_array(_isowatch_w.__isowatch_0, _isowatch_w.__isowatch_1, _isowatch_w.__isowatch_2, _isowatch_w.__isowatch_3, _isowatch_w.__isowatch_4, _isowatch_w.__isowatch_5)), '[]'::pg_catalog.json) FROM s2 _isowatch_w)::text END FROM sub"},
		{"main reads a table too",
			`WITH u AS (UPDATE accounts SET balance = balance - 1 WHERE id = $1 RETURNING id) SELECT seats.seat_no FROM seats JOIN u ON seats.show_id = u.id`,
			Read, []string{"accounts"}, ""},
		{"main is a write",
			`WITH gone AS (DELETE FROM seats WHERE show_id = $1 RETURNING seat_no) UPDATE accounts SET balance = balance + (SELECT count(*) FROM gone) WHERE id = $1`,
			Write, []string{"seats"},
			"WITH gone AS (DELETE FROM seats WHERE show_id = $1 RETURNING seat_no, old.xmin::text, old.show_id::text, old.seat_no::text, new.xmin::text, new.show_id::text, new.seat_no::text) " +
				"UPDATE accounts SET balance = balance + (SELECT count(*) FROM gone) WHERE id = $1 RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text, " +
				"(SELECT COALESCE(json_agg(json_build_array(_isowatch_w.__isowatch_0, _isowatch_w.__isowatch_1, _isowatch_w.__isowatch_2, _isowatch_w.__isowatch_3, _isowatch_w.__isowatch_4, _isowatch_w.__isowatch_5)), '[]'::pg_catalog.json) FROM gone _isowatch_w)::text"},
		{"main locks rows", `WITH u AS (UPDATE accounts SET balance = 0 WHERE id = $1 RETURNING id) SELECT seat_no FROM seats WHERE show_id = (SELECT id FROM u) FOR UPDATE`,
			Read, []string{"accounts"}, ""},
		{"read with star", `WITH sub AS (INSERT INTO accounts (id) VALUES ($1) RETURNING *) SELECT * FROM sub`, Untracked, nil, ""},
		{"read with alias star", `WITH sub AS (INSERT INTO accounts (id) VALUES ($1) RETURNING id) SELECT s.* FROM sub s`, Untracked, nil, ""},
		{"read as a whole row", `WITH sub AS (INSERT INTO accounts (id) VALUES ($1) RETURNING id) SELECT row_to_json(s) FROM sub s`, Untracked, nil, ""},
		{"own star is fine", `WITH sub AS (INSERT INTO accounts (id) VALUES ($1) RETURNING *) SELECT id FROM sub`, AggRead, []string{"accounts"}, ""},
		{"a WITH name hides a table", `WITH accounts AS (SELECT 1 AS id) SELECT id FROM accounts`, Untracked, nil, ""},
		{"a WITH name hides a table in a count", `WITH accounts AS (SELECT 1 AS id) SELECT count(*) FROM accounts`, Untracked, nil, ""},
		{"distinct main", `WITH sub AS (INSERT INTO accounts (id) VALUES ($1) RETURNING id) SELECT DISTINCT id FROM sub`, Untracked, nil, ""},
		{"insert into an unwatched table", `WITH sub AS (INSERT INTO users (id) VALUES ($1) RETURNING id) SELECT id FROM sub`, Untracked, nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Make(c.sql, cat)
			if p.Kind != c.kind {
				t.Fatalf("kind = %v (reason %q), want %v\n%s", p.Kind, p.Reason, c.kind, p.SQL)
			}
			var got []string
			for _, w := range p.WriteLists {
				got = append(got, w.Table.Name)
				if !strings.Contains(p.SQL, hiddenName(w.Col)) {
					t.Fatalf("no column %s in %s", hiddenName(w.Col), p.SQL)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(c.writes) {
				t.Fatalf("write lists %v, want %v\n%s", got, c.writes, p.SQL)
			}
			if c.kind == Untracked && p.SQL != c.sql {
				t.Fatalf("an untracked statement must be sent as written:\n%s", p.SQL)
			}
			if c.want != "" {
				if s := hiddenAlias.ReplaceAllString(p.SQL, ""); s != c.want {
					t.Fatalf("got  %s\nwant %s", s, c.want)
				}
			}
			if c.name == "main locks rows" && strings.Contains(p.SQL, "row_number") {
				t.Fatalf("window functions are not allowed with FOR UPDATE: %s", p.SQL)
			}
		})
	}
}
