package rewrite

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"regexp"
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
