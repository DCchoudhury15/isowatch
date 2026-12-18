package rewrite

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5"
	pg_query "github.com/pganalyze/pg_query_go/v6"
)

// TestRewrittenSQLRunsOnPostgres executes every rewritten statement from
// TestPlans on a real PostgreSQL 18 server. Set ISOWATCH_TEST_DSN to run it.
func TestRewrittenSQLRunsOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS accounts(id int PRIMARY KEY, balance int)`,
		`CREATE TABLE IF NOT EXISTS seats(show_id int, seat_no int, taken bool, PRIMARY KEY (show_id, seat_no))`,
		`CREATE TABLE IF NOT EXISTS users(id int PRIMARY KEY, name text)`,
		`CREATE SCHEMA IF NOT EXISTS billing`,
		`CREATE TABLE IF NOT EXISTS billing.ledger(id int PRIMARY KEY)`,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	params := regexp.MustCompile(`\$\d+`)
	queries := []string{
		"SELECT balance FROM accounts WHERE id = $1",
		"SELECT * FROM accounts ORDER BY id",
		"SELECT a.balance FROM accounts a WHERE a.id = $1 FOR UPDATE",
		"SELECT * FROM accounts",
		"SELECT taken FROM seats WHERE show_id = 1",
		"SELECT a.id FROM accounts a JOIN seats s ON s.show_id = a.id",
		"SELECT a.id FROM accounts a LEFT JOIN users u ON u.id = a.id",
		"SELECT id FROM billing.ledger",
		"SELECT a.id FROM accounts a JOIN users u USING (id)",
		"UPDATE accounts SET balance = $1 WHERE id = $2",
		"UPDATE accounts a SET balance = a.balance + 1 FROM users u WHERE u.id = a.id RETURNING a.balance",
		"DELETE FROM accounts WHERE id = 1",
		"INSERT INTO accounts (id, balance) VALUES (77, 2)",
		"INSERT INTO accounts (id, balance) VALUES (1, 2) ON CONFLICT (id) DO UPDATE SET balance = excluded.balance",
		"INSERT INTO accounts (id, balance) VALUES (1, 2) ON CONFLICT DO NOTHING",
		"MERGE INTO accounts a USING (VALUES (1, 5), (78, 7)) s (id, n) ON a.id = s.id WHEN MATCHED THEN UPDATE SET balance = a.balance + s.n WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.n)",
		"MERGE INTO accounts a USING (VALUES (78)) s (id) ON a.id = s.id WHEN MATCHED THEN DELETE RETURNING merge_action(), a.id",
		"MERGE INTO accounts a USING (VALUES (1)) s (id) ON a.id = s.id WHEN MATCHED THEN DO NOTHING",
		"DELETE FROM seats WHERE show_id = 1",
		"SELECT count(*) FROM accounts a LEFT JOIN users u ON u.id = a.id",
		"SELECT balance, count(*) FROM accounts GROUP BY balance ORDER BY 2 DESC",
		"SELECT s.show_id, count(*) FROM seats s JOIN accounts a ON a.id = s.show_id GROUP BY s.show_id HAVING count(*) > $1",
		"WITH sub AS (INSERT INTO accounts (id, balance) VALUES (9001, 0) RETURNING id), s2 AS (INSERT INTO seats (show_id, seat_no) VALUES ((SELECT id FROM sub), 1)) SELECT id FROM sub",
		"WITH u AS (UPDATE accounts SET balance = balance - 1 WHERE id = $1 RETURNING id) SELECT seats.seat_no FROM seats JOIN u ON seats.show_id = u.id",
		"WITH gone AS (DELETE FROM seats WHERE show_id = $1 RETURNING seat_no) UPDATE accounts SET balance = balance + (SELECT count(*) FROM gone) WHERE id = $1",
		"WITH u AS (UPDATE accounts SET balance = 0 WHERE id = $1 RETURNING id) SELECT seat_no FROM seats WHERE show_id = (SELECT id FROM u) FOR UPDATE",
		"WITH sub AS (INSERT INTO accounts (id) VALUES (9002) RETURNING *) SELECT id FROM sub",
		"WITH x AS (SELECT 1) SELECT id FROM accounts",
		"SELECT EXISTS (SELECT 1 FROM accounts WHERE balance > $1)",
		"SELECT NOT EXISTS (SELECT id FROM accounts a WHERE a.balance = 2 LIMIT 1) AS free, EXISTS (SELECT 1 FROM seats WHERE show_id = $1)",
		"SELECT EXISTS (SELECT 1 FROM billing.ledger)",
	}
	for _, q := range queries {
		p := Make(q, cat)
		if p.Kind != Read && p.Kind != Write && p.Kind != AggRead {
			t.Errorf("not tracked (%s): %s", p.Reason, q)
			continue
		}
		sql := params.ReplaceAllString(p.SQL, "1")
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, sql)
		if err == nil {
			for rows.Next() {
				if got := len(rows.FieldDescriptions()); got < p.Hidden {
					t.Errorf("%s: only %d columns, %d hidden", q, got, p.Hidden)
				}
			}
			err = rows.Err()
		}
		if err != nil {
			t.Errorf("rewritten SQL failed on PostgreSQL:\n  original:  %s\n  rewritten: %s\n  error: %v", q, sql, err)
		}
		_ = tx.Rollback(ctx)
	}
}

// A capped aggregate gives the app the same count and sum as before, and
// lists only MaxAggRows row versions. Set ISOWATCH_TEST_DSN to run it.
func TestCappedAggregateOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := fmt.Sprintf("iw_cap_%d", rand.Int63())
	if _, err := conn.Exec(ctx, "CREATE TABLE "+name+" (id int PRIMARY KEY, n int)"); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(context.Background(), "DROP TABLE "+name)
	if _, err := conn.Exec(ctx, "INSERT INTO "+name+" SELECT g, g FROM generate_series(1, 50) g"); err != nil {
		t.Fatal(err)
	}
	c := fakeCatalog{"public." + name: {Schema: "public", Name: name, PK: []string{"id"}, Unqualified: true}}
	for _, limit := range []int{0, 11} {
		p := MakeWith("SELECT count(*), sum(n) FROM "+name+" WHERE n > $1", c, Options{MaxAggRows: limit})
		if p.Kind != AggRead {
			t.Fatalf("not tracked: %s", p.Reason)
		}
		var count, sum int
		var hidden, snap string
		if err := conn.QueryRow(ctx, p.SQL, 0).Scan(&count, &sum, &hidden, &snap); err != nil {
			t.Fatalf("%s: %v", p.SQL, err)
		}
		if p.Snap != 2 || !regexp.MustCompile(`^\d+:\d+:[\d,]*$`).MatchString(snap) {
			t.Fatalf("snapshot column %d: %q", p.Snap, snap)
		}
		var rows [][]string
		if err := json.Unmarshal([]byte(hidden), &rows); err != nil {
			t.Fatal(err)
		}
		want := 50
		if limit > 0 {
			want = limit
		}
		if count != 50 || sum != 1275 || len(rows) != want {
			t.Fatalf("limit %d: count %d sum %d listed %d, want 50, 1275 and %d", limit, count, sum, len(rows), want)
		}
	}
}

// An aggregate over a join gives the app the same result. The driving
// table's rows are those of its own condition, and the joined rows are
// listed without the joined table's own condition: here the open issue 3
// too, as closing it would change the count. Set ISOWATCH_TEST_DSN to run
// it.
func TestJoinAggregateOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	sfx := fmt.Sprint(rand.Int63())
	label, issue, il := "iw_label_"+sfx, "iw_issue_"+sfx, "iw_il_"+sfx
	for _, q := range []string{
		"CREATE TABLE " + label + " (id int PRIMARY KEY, num_closed_issues int NOT NULL DEFAULT 0)",
		"CREATE TABLE " + issue + " (id int PRIMARY KEY, is_closed bool NOT NULL)",
		"CREATE TABLE " + il + " (id int PRIMARY KEY, issue_id int NOT NULL, label_id int NOT NULL)",
		"INSERT INTO " + label + " VALUES (1, 0), (2, 0)",
		"INSERT INTO " + issue + " VALUES (1, true), (2, true), (3, false), (4, true)",
		"INSERT INTO " + il + " VALUES (1, 1, 1), (2, 2, 1), (3, 3, 1), (4, 4, 2)",
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	defer conn.Exec(context.Background(), "DROP TABLE "+label+", "+issue+", "+il)
	c := fakeCatalog{
		"public." + label: {Schema: "public", Name: label, PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "num_closed_issues"}},
		"public." + issue: {Schema: "public", Name: issue, PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "is_closed"}},
		"public." + il:    {Schema: "public", Name: il, PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "issue_id", "label_id"}},
	}
	keys := func(hidden string) []string {
		var rows [][]string
		if err := json.Unmarshal([]byte(hidden), &rows); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r[1])
		}
		sort.Strings(out)
		return out
	}
	count := "SELECT count(*) FROM " + il + " JOIN " + issue + " ON " + il + ".issue_id = " + issue + ".id WHERE " + il + ".label_id = $1 AND is_closed"
	for _, limit := range []int{0, 2} {
		p := MakeWith(count, c, Options{MaxAggRows: limit})
		if p.Kind != AggRead || p.Snap != 3 || len(p.Preds) != 2 {
			t.Fatalf("plan %+v", p)
		}
		var n int
		var drive, joined, snap string
		if err := conn.QueryRow(ctx, p.SQL, 1).Scan(&n, &drive, &joined, &snap); err != nil {
			t.Fatalf("%s: %v", p.SQL, err)
		}
		d, j := keys(drive), keys(joined)
		if limit == 0 && (n != 2 || fmt.Sprint(d) != "[1 2 3]" || fmt.Sprint(j) != "[1 2 3]") {
			t.Fatalf("count %d, %s rows %v, %s rows %v", n, il, d, issue, j)
		}
		if limit > 0 && (n != 2 || len(d) != limit || len(j) != limit) {
			t.Fatalf("limit %d: count %d, listed %v and %v", limit, n, d, j)
		}
		if !regexp.MustCompile(`^\d+:\d+:[\d,]*$`).MatchString(snap) {
			t.Fatalf("snapshot %q", snap)
		}
	}

	p := Make("UPDATE "+label+" SET num_closed_issues = ("+count+") WHERE id = $1", c)
	if p.Kind != Write || p.Hidden != 7 || len(p.Preds) != 2 {
		t.Fatalf("plan %+v", p)
	}
	var oldX, oldID, newX, newID, drive, joined, snap string
	if err := conn.QueryRow(ctx, p.SQL, 1).Scan(&oldX, &oldID, &newX, &newID, &drive, &joined, &snap); err != nil {
		t.Fatalf("%s: %v", p.SQL, err)
	}
	var stored int
	if err := conn.QueryRow(ctx, "SELECT num_closed_issues FROM "+label+" WHERE id = 1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if d, j := keys(drive), keys(joined); stored != 2 || fmt.Sprint(d) != "[1 2 3]" || fmt.Sprint(j) != "[1 2 3]" {
		t.Fatalf("stored %d, listed %v and %v", stored, d, j)
	}
}

// GROUP BY and writes inside WITH: the app sees the same rows as without
// IsoWatch, and the lists hold the rows read or written, once. Set
// ISOWATCH_TEST_DSN to run it.
func TestListsOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	sfx := fmt.Sprint(rand.Int63())
	acc, seat := "iw_acc_"+sfx, "iw_seat_"+sfx
	for _, q := range []string{
		"CREATE TABLE " + acc + " (id int PRIMARY KEY, owner text, balance int)",
		"CREATE TABLE " + seat + " (show_id int, seat_no int, PRIMARY KEY (show_id, seat_no))",
		"INSERT INTO " + acc + " VALUES (1, 'ann', 10), (2, 'ann', 20), (3, 'bob', 30), (4, 'cy', 40)",
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	defer conn.Exec(context.Background(), "DROP TABLE "+acc+", "+seat)
	c := fakeCatalog{
		"public." + acc:  {Schema: "public", Name: acc, PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "owner", "balance"}},
		"public." + seat: {Schema: "public", Name: seat, PK: []string{"show_id", "seat_no"}, Unqualified: true, Columns: []string{"show_id", "seat_no"}},
	}
	// run returns the visible rows as text, and the hidden columns of
	// each row.
	run := func(sql string, hidden int, args ...any) ([]string, [][]*string) {
		t.Helper()
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		defer rows.Close()
		var vis []string
		var hid [][]*string
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			n := len(vals) - hidden
			vis = append(vis, fmt.Sprint(vals[:n]))
			h := make([]*string, hidden)
			for i, v := range vals[n:] {
				if v != nil {
					s := fmt.Sprint(v)
					h[i] = &s
				}
			}
			hid = append(hid, h)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return vis, hid
	}
	keysOf := func(list string) []string {
		var rows [][]*string
		if err := json.Unmarshal([]byte(list), &rows); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			k := ""
			for _, v := range r[1:] {
				if v == nil {
					k += "-"
				} else {
					k += *v
				}
				k += "/"
			}
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	grouped := "SELECT owner, count(*), sum(balance) FROM " + acc + " WHERE balance > $1 GROUP BY owner HAVING count(*) >= 1 ORDER BY owner"
	p := Make(grouped, c)
	if p.Kind != AggRead || len(p.Preds) != 1 || p.Snap == 0 {
		t.Fatalf("plan %+v", p)
	}
	want, _ := run(grouped, 0, 15)
	got, hid := run(p.SQL, p.Hidden, 15)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("GROUP BY results changed:\n got  %v\n want %v", got, want)
	}
	filled := 0
	for _, h := range hid {
		if h[p.Preds[0].Col] != nil {
			filled++
			if k := keysOf(*h[p.Preds[0].Col]); fmt.Sprint(k) != "[2/ 3/ 4/]" || h[p.Snap-1] == nil {
				t.Fatalf("listed %v, snapshot %v", k, h[p.Snap-1])
			}
		}
	}
	if filled != 1 {
		t.Fatalf("the list should be in exactly one row, it is in %d", filled)
	}

	ins := "WITH sub AS (INSERT INTO " + acc + " (id, owner, balance) VALUES ($1, 'dee', 0), ($2, 'dee', 0) RETURNING id), s2 AS (INSERT INTO " + seat +
		" (show_id, seat_no) SELECT id, 1 FROM sub) SELECT id FROM sub ORDER BY id"
	p = Make(ins, c)
	if p.Kind != AggRead || len(p.WriteLists) != 2 {
		t.Fatalf("plan %+v\n%s", p, p.SQL)
	}
	got, hid = run(p.SQL, p.Hidden, 10, 11)
	if fmt.Sprint(got) != "[[10] [11]]" {
		t.Fatalf("WITH results changed: %v", got)
	}
	filled = 0
	for _, h := range hid {
		if h[p.WriteLists[0].Col] == nil {
			continue
		}
		filled++
		var rows [][]*string
		if err := json.Unmarshal([]byte(*h[p.WriteLists[0].Col]), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0][0] != nil || rows[0][1] != nil || rows[0][2] == nil || rows[0][3] == nil {
			t.Fatalf("inserted rows: %v", *h[p.WriteLists[0].Col])
		}
		if k := keysOf(*h[p.WriteLists[1].Col]); len(k) != 2 {
			t.Fatalf("seat rows: %v", *h[p.WriteLists[1].Col])
		}
	}
	if filled != 1 {
		t.Fatalf("the lists should be in exactly one row, they are in %d", filled)
	}

	del := "WITH gone AS (DELETE FROM " + seat + " WHERE show_id = $1 RETURNING seat_no) UPDATE " + acc + " SET balance = balance + (SELECT count(*) FROM gone) WHERE id = $1"
	p = Make(del, c)
	if p.Kind != Write || len(p.WriteLists) != 1 {
		t.Fatalf("plan %+v", p)
	}
	_, hid = run(p.SQL, p.Hidden, 10)
	if len(hid) != 1 || hid[0][p.WriteLists[0].Col] == nil {
		t.Fatalf("hidden %v", hid)
	}
	var gone [][]*string
	if err := json.Unmarshal([]byte(*hid[0][p.WriteLists[0].Col]), &gone); err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 || gone[0][0] == nil || gone[0][3] != nil {
		t.Fatalf("deleted rows: %s", *hid[0][p.WriteLists[0].Col])
	}
	var bal int
	if err := conn.QueryRow(ctx, "SELECT balance FROM "+acc+" WHERE id = 10").Scan(&bal); err != nil || bal != 1 {
		t.Fatalf("balance %d, %v", bal, err)
	}
}

// An insert guarded by NOT EXISTS lists its new row when the row matches
// the condition, and nothing when it does not. An insert the condition
// stops returns no row.
func TestNotExistsOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `CREATE TABLE iw_booking (id int PRIMARY KEY, room int, day int)`); err != nil {
		t.Fatal(err)
	}
	c := fakeCatalog{"public.iw_booking": {Schema: "public", Name: "iw_booking", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "room", "day"}}}
	p := Make(`INSERT INTO iw_booking (id, room, day) SELECT $1, $2, $3 WHERE NOT EXISTS (SELECT 1 FROM iw_booking WHERE room = $2 AND day = $4)`, c)
	if len(p.Preds) != 1 || p.Snap == 0 {
		t.Fatalf("plan: %+v", p)
	}
	run := func(args ...any) (newXmin, list string, ok bool) {
		t.Helper()
		rows, err := tx.Query(ctx, p.SQL, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if !rows.Next() {
			return "", "", false
		}
		vals, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		return vals[2].(string), vals[p.Preds[0].Col].(string), true
	}
	x, list, ok := run(1, 5, 7, 7)
	if !ok || list != `[["`+x+`", "1"]]` {
		t.Fatalf("matching insert: ok %v, list %s, new xmin %s", ok, list, x)
	}
	if _, _, ok := run(2, 5, 7, 7); ok {
		t.Fatal("the second booking of room 5 on day 7 was inserted")
	}
	if _, list, ok := run(3, 5, 8, 9); !ok || list != "[]" {
		t.Fatalf("a row that does not match the condition: ok %v, list %s", ok, list)
	}
}

// Every kind of condition a check may have is evaluated on new rows by a
// real server exactly as a SELECT with it would: the INSERT never fails
// because of it, and lists a new row only when the condition holds for it.
func TestChecksRunOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `CREATE TABLE iw_chk (id int PRIMARY KEY, room int, day int, who text, email text, active bool, note text)`); err != nil {
		t.Fatal(err)
	}
	c := fakeCatalog{"public.iw_chk": {Schema: "public", Name: "iw_chk", PK: []string{"id"}, Unqualified: true,
		Columns: []string{"id", "room", "day", "who", "email", "active", "note"}}}
	ins := Make(`INSERT INTO iw_chk (id, room, day, who, email, active, note) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`, c)
	rows := [][]any{
		{5, 7, "alice", "a@x.com", true, nil},
		{6, 12, "Bob ", "B@Y.org", false, "n"},
		{nil, nil, nil, nil, nil, nil},
	}
	cases := []struct {
		cond string
		args []any
	}{
		{"room = $1 AND day = $2", []any{5, 7}},
		{"room = $1 OR day = $2", []any{6, 7}},
		{"NOT (room = $1)", []any{5}},
		{"lower(email) = lower($1)", []any{"A@X.COM"}},
		{"upper(btrim(who)) = $1", []any{"BOB"}},
		{"room IN ($1, $2, 3)", []any{1, 5}},
		{"room NOT IN ($1, 2)", []any{5}},
		{"room = ANY($1)", []any{[]int32{6, 9}}},
		{"room <> ALL($1)", []any{[]int32{6}}},
		{"room = ANY(ARRAY[$1, 4])", []any{5}},
		{"day BETWEEN $1 AND $2", []any{1, 10}},
		{"day NOT BETWEEN $1 AND $2", []any{1, 10}},
		{"note IS NULL", nil},
		{"note IS NOT NULL AND room > $1", []any{1}},
		{"active", nil},
		{"active IS NOT TRUE", nil},
		{"room IS DISTINCT FROM $1", []any{5}},
		{"room IS NOT DISTINCT FROM $1", []any{nil}},
		{"length(who) > $1", []any{4}},
		{"room = $1::int", []any{5}},
		{"room < day", nil},
		{"room = 5 AND who = 'alice'", nil},
		{"$1 = room", []any{6}},
	}
	id := 0
	for _, tc := range cases {
		pr, ok := CheckOf("SELECT id FROM iw_chk WHERE "+tc.cond, c)
		if !ok {
			t.Errorf("%s: not a check", tc.cond)
			continue
		}
		cp, ok := WithChecks(ins, []string{pr.Text}, 7)
		if !ok {
			t.Errorf("%s: no checks added to the INSERT", tc.cond)
			continue
		}
		extra := make([]any, len(pr.Params))
		for i, n := range pr.Params {
			extra[i] = tc.args[n-1]
		}
		for _, r := range rows {
			id++
			args := append(append([]any{id}, r...), extra...)
			var list string
			var got int
			if err := tx.QueryRow(ctx, cp.SQL, args...).Scan(&got, nil, nil, nil, nil, &list, nil); err != nil {
				t.Fatalf("%s: %v\n%s", tc.cond, err, cp.SQL)
			}
			var holds bool
			q := fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM iw_chk WHERE id = %d AND (%s))", id, tc.cond)
			if err := tx.QueryRow(ctx, q, tc.args...).Scan(&holds); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if got != id || (list != "[]") != holds {
				t.Errorf("%s on row %v: id %d, list %s, condition holds %v", tc.cond, r, got, list, holds)
			}
		}
	}
}

// Why LIKE is not in the grammar of checks: a pattern that ends with the
// escape character is only an error once it meets a row, and only some
// rows ('ab' fails, 'a' does not). The check found no rows and ran fine;
// the same condition on the new row would make the app's INSERT fail.
func TestLikeFailsOnlyOnARow(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `CREATE TABLE iw_like (id int PRIMARY KEY, who text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM iw_like WHERE who LIKE $1`, `a\`); err != nil {
		t.Fatalf("the check on no rows: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO iw_like VALUES (1, 'ab') RETURNING (new.who LIKE $1)`, `a\`); err == nil {
		t.Fatal("LIKE with this pattern did not fail on a row; the grammar could allow it")
	}
	if safeCond(mustWhere(t, `who LIKE $1`)) {
		t.Fatal("LIKE is accepted")
	}
}

func mustWhere(t *testing.T, cond string) *pg_query.Node {
	t.Helper()
	tree, err := pg_query.Parse("SELECT 1 FROM x WHERE " + cond)
	if err != nil {
		t.Fatal(err)
	}
	return tree.Stmts[0].Stmt.GetSelectStmt().WhereClause
}

// SELECT EXISTS gives the app the same answer with IsoWatch, and lists at
// most one of the rows it found.
func TestExistsOnPostgres(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `CREATE TABLE iw_ex (id int PRIMARY KEY, room int); INSERT INTO iw_ex SELECT g, g % 3 FROM generate_series(1, 30) g`); err != nil {
		t.Fatal(err)
	}
	c := fakeCatalog{"public.iw_ex": {Schema: "public", Name: "iw_ex", PK: []string{"id"}, Unqualified: true, Columns: []string{"id", "room"}}}
	p := Make("SELECT EXISTS (SELECT 1 FROM iw_ex WHERE room = $1), NOT EXISTS (SELECT 1 FROM iw_ex WHERE room = $1 AND id > $2)", c)
	if p.Kind != AggRead || len(p.Preds) != 2 || p.Snap != 3 {
		t.Fatalf("plan %+v", p)
	}
	for _, tc := range []struct {
		room, id int
		a, b     bool
		la, lb   int
	}{
		{1, 0, true, false, 1, 1},
		{2, 100, true, true, 1, 0},
		{7, 0, false, true, 0, 0},
	} {
		var a, b bool
		var la, lb, snap string
		if err := tx.QueryRow(ctx, p.SQL, tc.room, tc.id).Scan(&a, &b, &la, &lb, &snap); err != nil {
			t.Fatalf("%s: %v", p.SQL, err)
		}
		var ra, rb [][]string
		if err := json.Unmarshal([]byte(la), &ra); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(lb), &rb); err != nil {
			t.Fatal(err)
		}
		if a != tc.a || b != tc.b || len(ra) != tc.la || len(rb) != tc.lb || snap == "" {
			t.Errorf("room %d, id %d: %v %v, lists %s %s", tc.room, tc.id, a, b, la, lb)
		}
	}
}
