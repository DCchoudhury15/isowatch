package checker

import (
	"strings"
	"testing"

	"github.com/DCchoudhury15/isowatch/history"
)

// lockCase is a query, and what lockFor must say about it. The same cases
// run against a real PostgreSQL in lock_db_test.go: it has to agree.
type lockCase struct {
	name  string
	sql   string
	table string // the table whose rows were read
	how   lockHow
	first string // the statement that locks the rows first
	why   string
	// For the real database: the parameters, and the keys of the rows of
	// table that the query reads.
	args []any
	rows string
	// add is what happens when FOR UPDATE is added to the query anyway:
	// PostgreSQL refuses it, or it misses some of the rows, or it works
	// (and lockFor was careful for nothing).
	add string
}

var lockCases = []lockCase{
	// FOR UPDATE can be added.
	{name: "one row", sql: "SELECT balance FROM accounts WHERE id = $1", table: "accounts", how: lockAdd, args: []any{1}, rows: "1"},
	{name: "with its schema", sql: "SELECT id FROM SCHEMA.accounts WHERE owner = $1", table: "accounts", how: lockAdd, args: []any{"ann"}, rows: "1 2"},
	{name: "written by an ORM", sql: `SELECT * FROM "accounts" WHERE "accounts"."id" = $1 ORDER BY "accounts"."id" LIMIT $2;`, table: "accounts", how: lockAdd, args: []any{2, 1}, rows: "2"},
	{name: "rows of a rule", sql: "SELECT id FROM doctors WHERE shift = $1 AND on_call", table: "doctors", how: lockAdd, args: []any{1}, rows: "1 2"},
	{name: "common functions and types", sql: "SELECT coalesce(lower(owner), ''), balance::numeric(10,2), CAST(balance AS numeric(8,2)), extract(epoch FROM now()) FROM accounts WHERE id IN ($1, $2)", table: "accounts", how: lockAdd, args: []any{1, 3}, rows: "1 3"},
	{name: "a column called count", sql: "SELECT id AS count, t.balance AS order FROM accounts t WHERE id = $1", table: "accounts", how: lockAdd, args: []any{1}, rows: "1"},
	{name: "a join", sql: "SELECT a.id, m.user_id FROM accounts a JOIN members m ON m.account_id = a.id WHERE a.id = $1", table: "accounts", how: lockAdd, args: []any{1}, rows: "1"},
	{name: "the other table of a join", sql: "SELECT a.id, m.user_id FROM accounts a, members m WHERE m.account_id = a.id AND a.id = $1", table: "members", how: lockAdd, args: []any{1}, rows: "11 12"},
	{name: "aggregate only in a subquery of another table", sql: "SELECT id FROM accounts WHERE id = (SELECT min(account_id) FROM members)", table: "accounts", how: lockAdd, rows: "1"},
	{name: "distinct from", sql: "SELECT id, owner IS DISTINCT FROM 'ann' FROM accounts WHERE owner IS NOT DISTINCT FROM 'bob'", table: "accounts", how: lockAdd, rows: "3"},
	{name: "strings and comments that look like SQL", sql: "SELECT id, 'count(*) FROM x GROUP BY', E'it\\'s', $q$ UNION $q$ /* DISTINCT /* nested */ */ FROM accounts -- LEFT JOIN y\n WHERE id = 1", table: "accounts", how: lockAdd, rows: "1"},
	{name: "a weaker lock", sql: "SELECT balance FROM accounts WHERE id = 1 FOR KEY SHARE", table: "accounts", how: lockAdd, rows: "1"},

	// PostgreSQL refuses FOR UPDATE: lock the rows first.
	{name: "count", sql: "SELECT count(*) FROM doctors WHERE shift = 1 AND on_call", table: "doctors", why: "count",
		first: "SELECT 1 FROM doctors WHERE shift = 1 AND on_call FOR UPDATE", rows: "1 2", add: "refused"},
	{name: "count everything", sql: "SELECT COUNT (id) FROM doctors;", table: "doctors", why: "count",
		first: "SELECT 1 FROM doctors FOR UPDATE", rows: "1 2 3", add: "refused"},
	{name: "sum inside another function", sql: "select coalesce(sum(balance), 0) from accounts where owner = $1", table: "accounts", why: "sum",
		first: "SELECT 1 from accounts where owner = $1 FOR UPDATE", args: []any{"ann"}, rows: "1 2", add: "refused"},
	{name: "group by, order, limit", sql: "SELECT owner FROM accounts WHERE id > 0 GROUP BY owner ORDER BY owner LIMIT 1", table: "accounts", why: "GROUP BY",
		first: "SELECT 1 FROM accounts WHERE id > 0 FOR UPDATE", rows: "1 2 3", add: "refused"},
	{name: "having", sql: "SELECT 'many' FROM accounts HAVING count(*) > 1", table: "accounts", why: "HAVING",
		first: "SELECT 1 FROM accounts FOR UPDATE", rows: "1 2 3", add: "refused"},
	{name: "distinct", sql: "SELECT DISTINCT owner FROM accounts WHERE balance >= 0", table: "accounts", why: "DISTINCT",
		first: "SELECT 1 FROM accounts WHERE balance >= 0 FOR UPDATE", rows: "1 2 3", add: "refused"},
	{name: "distinct on", sql: "SELECT DISTINCT ON (owner) owner, id FROM accounts ORDER BY owner, id", table: "accounts", why: "DISTINCT",
		first: "SELECT 1 FROM accounts FOR UPDATE", rows: "1 2 3", add: "refused"},
	{name: "window function", sql: "SELECT id, row_number() OVER (ORDER BY id) FROM accounts WHERE owner = 'ann'", table: "accounts", why: "a window function",
		first: "SELECT 1 FROM accounts WHERE owner = 'ann' FOR UPDATE", rows: "1 2", add: "refused"},
	{name: "count over a join", sql: "SELECT count(*) FROM accounts a JOIN members AS m ON m.account_id = a.id WHERE a.id = 1", table: "members", why: "count",
		first: "SELECT 1 FROM accounts a JOIN members AS m ON m.account_id = a.id WHERE a.id = 1 FOR UPDATE", rows: "11 12", add: "refused"},
	{name: "union", sql: "SELECT id FROM accounts WHERE id = 1 UNION SELECT id FROM accounts WHERE id = 2", table: "accounts", why: "UNION", rows: "1 2", add: "refused"},

	// Accepted, but not known to lock the right rows.
	{name: "a function that is not known", sql: "SELECT id, generate_series(1, 2) FROM accounts WHERE id = 1", table: "accounts",
		first: "SELECT 1 FROM accounts WHERE id = 1 FOR UPDATE", rows: "1", add: "refused"},
	{name: "exists", sql: "SELECT EXISTS (SELECT 1 FROM doctors WHERE shift = 1 AND on_call)", table: "doctors", rows: "1 2", add: "misses rows"},
	{name: "a value from a subquery", sql: "SELECT (SELECT balance FROM accounts WHERE id = 1)", table: "accounts", rows: "1", add: "misses rows"},
	{name: "rows read only by a subquery", sql: "SELECT id FROM accounts WHERE id IN (SELECT account_id FROM members WHERE user_id = 7)", table: "members", rows: "12", add: "misses rows"},
	{name: "the table is also in a subquery", sql: "SELECT id FROM accounts WHERE balance > (SELECT avg(balance) FROM accounts)", table: "accounts", rows: "1 2 3", add: "misses rows"},
	{name: "a subquery in from", sql: "SELECT x.id FROM (SELECT id FROM accounts WHERE id = 1) x", table: "accounts", rows: "1", add: "works"},
	{name: "with", sql: "WITH x AS (SELECT id FROM accounts WHERE id = 1) SELECT id FROM x", table: "accounts", rows: "1", add: "misses rows"},
	{name: "outer join", sql: "SELECT a.id, m.id FROM accounts a LEFT JOIN members m ON m.account_id = a.id", table: "members", rows: "11 12", add: "refused"},
	{name: "for update of the other table", sql: "SELECT a.id FROM accounts a JOIN members m ON m.account_id = a.id FOR UPDATE OF a", table: "members", rows: "11 12",
		first: "SELECT 1 FROM accounts a JOIN members m ON m.account_id = a.id FOR UPDATE", add: "works"},

	// Locks the rows already.
	{name: "for update", sql: "SELECT balance FROM accounts WHERE id = $1 FOR UPDATE", table: "accounts", how: lockHas, args: []any{1}, rows: "1"},
	{name: "for no key update", sql: "SELECT balance FROM accounts WHERE id = 1 for no key update nowait", table: "accounts", how: lockHas, rows: "1"},
}

func TestLockFor(t *testing.T) {
	for _, c := range lockCases {
		t.Run(c.name, func(t *testing.T) {
			sql := strings.ReplaceAll(c.sql, "SCHEMA", "public")
			got := lockFor(sql, "public."+c.table)
			if want := (lockPlan{how: c.how, first: c.first, why: c.why}); got != want {
				t.Fatalf("%s\n got %+v\nwant %+v", sql, got, want)
			}
		})
	}
}

// Statements lockFor cannot read never lead to "add FOR UPDATE to".
func TestLockForIsCareful(t *testing.T) {
	for _, sql := range []string{
		"", ";", "x", "UPDATE accounts SET balance = 0", "DECLARE c CURSOR FOR SELECT id FROM accounts",
		"(SELECT id FROM accounts)", "SELECT", "SELECT id", "SELECT id FROM", "SELECT id FROM other",
		"SELECT 'open FROM accounts", `SELECT "open FROM accounts`, "SELECT 1 /* open FROM accounts", "SELECT $x$ FROM accounts",
		"SELECT (id FROM accounts", "SELECT id) FROM accounts", "SELECT E'\\' FROM accounts", "SELECT id INTO copy FROM accounts",
		"SELECT id FROM other.accounts", "SELECT x.accounts FROM x", "SELECT id FROM accounts(1)",
	} {
		if p := lockFor(sql, "public.accounts"); p.how != lockBefore {
			t.Errorf("%q: %+v", sql, p)
		}
	}
}

// FuzzLockFor: whatever the SQL is, lockFor must not crash, and what it
// tells the user to run comes from the query itself.
func FuzzLockFor(f *testing.F) {
	for _, c := range lockCases {
		f.Add(c.sql, "public."+c.table)
	}
	f.Fuzz(func(t *testing.T, sql, table string) {
		p := lockFor(sql, table)
		if p.first == "" {
			return
		}
		body, ok := strings.CutPrefix(p.first, "SELECT 1 ")
		body, ok2 := strings.CutSuffix(body, " FOR UPDATE")
		if !ok || !ok2 || !strings.Contains(sql, body) {
			t.Fatalf("%q gave %q", sql, p.first)
		}
	})
}

// skewPair is two transactions that each ran the query sql, read the row the
// other one changed, and then changed their own.
func skewPair(sql string) (*history.Txn, *history.Txn) {
	stmts := []string{sql, "UPDATE doctors SET on_call = false WHERE id = $1"}
	a := txn("A", []uint32{101}, []history.Read{rd("public.doctors", "1", 5, 0), rd("public.doctors", "2", 5, 0)}, []history.Write{upd("public.doctors", "1", 5, 101, 1)})
	b := txn("B", []uint32{102}, []history.Read{rd("public.doctors", "1", 5, 0), rd("public.doctors", "2", 5, 0)}, []history.Write{upd("public.doctors", "2", 5, 102, 1)})
	for _, x := range []*history.Txn{a, b} {
		x.Statements = stmts
		x.Writes[0].Q = 1
	}
	return a, b
}

// PostgreSQL refuses SELECT count(*) ... FOR UPDATE, so an alert about a
// count must not suggest it.
func TestFixForACount(t *testing.T) {
	a, b := skewPair("SELECT count(*) FROM doctors WHERE shift = $1 AND on_call")
	c := New(Options{})
	got := mustOne(t, append(c.Add(a), c.Add(b)...), WriteSkew)
	want := `Lock the rows before "SELECT count(*) FROM doctors WHERE shift = $1 AND on_call" reads them: ` +
		`run "SELECT 1 FROM doctors WHERE shift = $1 AND on_call FOR UPDATE" first, in the same transaction ` +
		`(PostgreSQL does not accept FOR UPDATE in a query with count). Or enforce the rule`
	if !strings.Contains(got.Fix, want) || strings.Contains(got.Fix, "add FOR UPDATE to") {
		t.Fatalf("fix: %s\nwant: %s", got.Fix, want)
	}

	// When the locking statement cannot be made from the query, the alert
	// still names the table.
	a, b = skewPair("SELECT EXISTS (SELECT 1 FROM doctors WHERE shift = $1 AND on_call)")
	c = New(Options{})
	got = mustOne(t, append(c.Add(a), c.Add(b)...), WriteSkew)
	if !strings.Contains(got.Fix, `run "SELECT ... FROM public.doctors WHERE ... FOR UPDATE" first`) || strings.Contains(got.Fix, "add FOR UPDATE to") {
		t.Fatalf("fix: %s", got.Fix)
	}
}

// Only the reads that take no lock yet are named.
func TestFixSkipsReadsThatLock(t *testing.T) {
	a, _ := skewPair("SELECT id FROM doctors WHERE on_call FOR UPDATE")
	_, b := skewPair("SELECT id FROM doctors WHERE on_call")
	c := New(Options{})
	got := mustOne(t, append(c.Add(a), c.Add(b)...), WriteSkew)
	if !strings.Contains(got.Fix, `add FOR UPDATE to "SELECT id FROM doctors WHERE on_call".`) || strings.Contains(got.Fix, `FOR UPDATE"`) {
		t.Fatalf("fix: %s", got.Fix)
	}
}

// When a request reads in one transaction and writes in the next, FOR UPDATE
// on the read alone does nothing: the lock is gone before the write.
func TestFixForSeparateTransactions(t *testing.T) {
	ra, wa := splitRequest("reqA", 700, 700, 701, 1, 3)
	rb, wb := splitRequest("reqB", 700, 701, 702, 2, 4)
	c := New(Options{GroupBy: ByTrace})
	var all []Anomaly
	for _, x := range []*history.Txn{ra, rb, wa, wb} {
		if len(x.Reads) > 0 {
			x.Statements = []string{"SELECT balance FROM acct WHERE id = $1"}
		} else {
			x.Statements = []string{"UPDATE acct SET balance = $1 WHERE id = $2"}
		}
		all = append(all, c.Add(x)...)
	}
	got := mustOne(t, all, LostUpdate)
	if !strings.HasPrefix(got.Fix, "The read and the write ran in two separate transactions") || !strings.Contains(got.Fix, `add FOR UPDATE to "SELECT balance FROM acct WHERE id = $1"`) {
		t.Fatalf("fix: %s", got.Fix)
	}

	// One transaction per request, also checked by trace: nothing to add.
	t1, t2 := lostUpdatePair()
	t1.TraceID, t2.TraceID = "reqA", "reqB"
	c = New(Options{GroupBy: ByTrace})
	c.Add(t1)
	if got := mustOne(t, c.Add(t2), LostUpdate); strings.Contains(got.Fix, "separate transactions") {
		t.Fatalf("fix: %s", got.Fix)
	}
}
