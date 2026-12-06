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
		"DELETE FROM seats WHERE show_id = 1",
	}
	for _, q := range queries {
		p := Make(q, cat)
		if p.Kind != Read && p.Kind != Write {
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
