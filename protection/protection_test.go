package protection

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fakeDB struct{}

func (fakeDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("no database")
}

func (fakeDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("no database")
}

// These tests need a real PostgreSQL server, for example:
//
//	ISOWATCH_TEST_DSN=postgres://postgres:postgres@localhost:55432/postgres go test ./protection/
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func freshTable(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	name := fmt.Sprintf("iw_prot_%d", rand.Int64())
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+name) })
	return name
}

func TestValidTable(t *testing.T) {
	good := []string{"isowatch_protected", "isowatch.protected", "_x", "t$1"}
	for _, n := range good {
		if err := ValidTable(n); err != nil {
			t.Errorf("%q should be valid: %v", n, err)
		}
	}
	bad := []string{"", "Protected", `"x"`, "a.b.c", "1abc", "x; DROP TABLE accounts", "x y", "a..b", "x.", "x-y",
		strings.Repeat("a", 64), "x." + strings.Repeat("a", 64)}
	for _, n := range bad {
		if err := ValidTable(n); err == nil {
			t.Errorf("%q should be rejected", n)
		}
	}
	if _, err := NewPostgres(nil, ""); err == nil {
		t.Error("a store without a database should be refused")
	}
}

func TestDefaultTableName(t *testing.T) {
	p, err := NewPostgres(fakeDB{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Table() != DefaultTable || DefaultTable != "isowatch_protected" {
		t.Fatalf("table = %q", p.Table())
	}
}

func TestPostgresStore(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	table := freshTable(t, pool)
	s, err := NewPostgres(pool, table)
	if err != nil {
		t.Fatal(err)
	}

	// No table yet: nothing is protected, and that is not an error.
	names, err := s.List(ctx)
	if err != nil || len(names) != 0 {
		t.Fatalf("missing table: %v %v", names, err)
	}
	if err := s.Remove(ctx, "deposit"); err != nil {
		t.Fatalf("remove from a missing table: %v", err)
	}

	// Add creates the table on first use.
	if err := s.Add(ctx, "deposit", "lost-update: Lost update on public.accounts(1)", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(ctx, "deposit", "a second reason is ignored", time.Time{}); err != nil {
		t.Fatalf("adding twice must not fail: %v", err)
	}
	if err := s.Add(ctx, "withdraw", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	names, err = s.List(ctx)
	slices.Sort(names)
	if err != nil || !slices.Equal(names, []string{"deposit", "withdraw"}) {
		t.Fatalf("list = %v %v", names, err)
	}
	var reason string
	if err := pool.QueryRow(ctx, "SELECT reason FROM "+table+" WHERE name = 'deposit'").Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "lost-update: Lost update on public.accounts(1)" {
		t.Fatalf("the first reason should be kept, got %q", reason)
	}

	if err := s.Remove(ctx, "deposit"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, "deposit"); err != nil {
		t.Fatalf("removing twice must not fail: %v", err)
	}
	names, err = s.List(ctx)
	if err != nil || !slices.Equal(names, []string{"withdraw"}) {
		t.Fatalf("after remove: %v %v", names, err)
	}
}

// A protection with an end stops at that end, by the database's clock.
// Adding a name again keeps the later end, no end wins, and a name whose
// protection ended is protected again with the new reason.
func TestPostgresStoreExpiry(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	table := freshTable(t, pool)
	s, err := NewPostgres(pool, table)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	list := func() []string {
		t.Helper()
		names, err := s.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(names)
		return names
	}
	ends := func(name string) *time.Time {
		t.Helper()
		var end *time.Time
		if err := pool.QueryRow(ctx, "SELECT expires_at FROM "+table+" WHERE name = $1", name).Scan(&end); err != nil {
			t.Fatal(err)
		}
		return end
	}
	add := func(name, reason string, until time.Time) {
		t.Helper()
		if err := s.Add(ctx, name, reason, until); err != nil {
			t.Fatal(err)
		}
	}

	add("ended", "first", now.Add(-time.Minute))
	add("later", "", now.Add(time.Hour))
	add("later", "", now.Add(time.Minute)) // keeps the later end
	add("forever", "", time.Time{})
	add("forever", "", now.Add(time.Minute)) // no end wins
	add("becomes-forever", "", now.Add(time.Minute))
	add("becomes-forever", "", time.Time{})
	if got := list(); !slices.Equal(got, []string{"becomes-forever", "forever", "later"}) {
		t.Fatalf("list = %v", got)
	}
	if e := ends("later"); e == nil || e.Before(now.Add(59*time.Minute)) {
		t.Fatalf("later ends at %v, want the later end", e)
	}
	if ends("forever") != nil || ends("becomes-forever") != nil {
		t.Fatal("a protection without an end must keep no end")
	}

	// Protected again after it ended: the new end and reason count.
	add("ended", "second", now.Add(time.Hour))
	if got := list(); !slices.Contains(got, "ended") {
		t.Fatalf("protected again, list = %v", got)
	}
	var reason string
	if err := pool.QueryRow(ctx, "SELECT reason FROM "+table+" WHERE name = 'ended'").Scan(&reason); err != nil || reason != "second" {
		t.Fatalf("reason %q, %v; want the new one", reason, err)
	}
}

// A table made before expires_at existed gets the column on first use, and
// its names stay protected.
func TestPostgresStoreUpgradesAnOldTable(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	table := freshTable(t, pool)
	old := `CREATE TABLE ` + table + ` (name text PRIMARY KEY, reason text NOT NULL DEFAULT '', added_at timestamptz NOT NULL DEFAULT now())`
	if _, err := pool.Exec(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO "+table+" (name) VALUES ('deposit')"); err != nil {
		t.Fatal(err)
	}
	s, err := NewPostgres(pool, table)
	if err != nil {
		t.Fatal(err)
	}
	names, err := s.List(ctx)
	if err != nil || !slices.Equal(names, []string{"deposit"}) {
		t.Fatalf("list on an old table = %v, %v", names, err)
	}
	if err := s.Add(ctx, "withdraw", "", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	names, _ = s.List(ctx)
	slices.Sort(names)
	if !slices.Equal(names, []string{"deposit", "withdraw"}) {
		t.Fatalf("list = %v", names)
	}
}

// limitedPool connects as a new role that has only the given privileges on
// table, like a collector user that was granted only what it needs.
func limitedPool(t *testing.T, admin *pgxpool.Pool, table, privileges string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	role := fmt.Sprintf("iw_role_%d", rand.Int64N(1<<40))
	password := fmt.Sprintf("p%x", rand.Uint64())
	for _, q := range []string{
		"CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'",
		"GRANT " + privileges + " ON " + table + " TO " + role,
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := admin.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, password
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(ctx, "DROP OWNED BY "+role)
		_, _ = admin.Exec(ctx, "DROP ROLE "+role)
	})
	return pool
}

// A user with SELECT and INSERT only (no UPDATE) can still protect names
// without an end, as before ends existed. A name with an end fails with an
// error that says what is missing.
func TestStoreWithoutUpdatePrivilege(t *testing.T) {
	admin := testPool(t)
	ctx := context.Background()
	table := freshTable(t, admin)
	if _, err := admin.Exec(ctx, CreateTableSQL(table)); err != nil {
		t.Fatal(err)
	}
	s, err := NewPostgres(limitedPool(t, admin, table, "SELECT, INSERT"), table)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(ctx, "deposit", "", time.Time{}); err != nil {
		t.Fatalf("a name without an end: %v", err)
	}
	if err := s.Add(ctx, "deposit", "", time.Time{}); err != nil {
		t.Fatalf("the same name again: %v", err)
	}
	err = s.Add(ctx, "withdraw", "", time.Now().Add(time.Hour))
	if err == nil || !strings.Contains(err.Error(), "UPDATE") {
		t.Fatalf("a name with an end should fail and name UPDATE, got %v", err)
	}
	if names, err := s.List(ctx); err != nil || !slices.Equal(names, []string{"deposit"}) {
		t.Fatalf("list = %v, %v", names, err)
	}
}

// A table made before expires_at existed, used by a role that does not own
// it, keeps working the old way: every name is protected without an end.
func TestOldTableNotOwned(t *testing.T) {
	admin := testPool(t)
	ctx := context.Background()
	table := freshTable(t, admin)
	old := `CREATE TABLE ` + table + ` (name text PRIMARY KEY, reason text NOT NULL DEFAULT '', added_at timestamptz NOT NULL DEFAULT now())`
	if _, err := admin.Exec(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "INSERT INTO "+table+" (name) VALUES ('deposit')"); err != nil {
		t.Fatal(err)
	}
	limited := limitedPool(t, admin, table, "SELECT, INSERT, UPDATE, DELETE")
	// A store whose first call is Add.
	first, err := NewPostgres(limited, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Add(ctx, "transfer", "", time.Time{}); err != nil {
		t.Fatalf("Add as the first call: %v", err)
	}
	if _, err := admin.Exec(ctx, "DELETE FROM "+table+" WHERE name = 'transfer'"); err != nil {
		t.Fatal(err)
	}
	// A store whose first call is List.
	s, err := NewPostgres(limited, table)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time without trying to add the column
		if names, err := s.List(ctx); err != nil || !slices.Equal(names, []string{"deposit"}) {
			t.Fatalf("list = %v, %v", names, err)
		}
	}
	if err := s.Add(ctx, "withdraw", "", time.Time{}); err != nil {
		t.Fatalf("a name without an end: %v", err)
	}
	if err := s.Add(ctx, "audit", "", time.Now().Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "expires_at") {
		t.Fatalf("a name with an end should fail and name the column, got %v", err)
	}
	names, _ := s.List(ctx)
	slices.Sort(names)
	if !slices.Equal(names, []string{"deposit", "withdraw"}) {
		t.Fatalf("list = %v", names)
	}
}

// A row written by another program (like the collector) with only the
// columns from the contract is read by the store.
func TestReadsRowsWrittenByOthers(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	schema := fmt.Sprintf("iw_prot_schema_%d", rand.Int64())
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })
	table := schema + ".protected"
	s, err := NewPostgres(pool, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTable(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTable(ctx); err != nil {
		t.Fatalf("creating twice must not fail: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO "+table+" (name, reason) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING", "transfer", "from the collector"); err != nil {
		t.Fatal(err)
	}
	names, err := s.List(ctx)
	if err != nil || !slices.Equal(names, []string{"transfer"}) {
		t.Fatalf("list = %v %v", names, err)
	}
}

func TestStoreErrorsAreReturned(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	table := freshTable(t, pool)
	// A table with the right name but the wrong shape: every call fails.
	if _, err := pool.Exec(ctx, "CREATE TABLE "+table+" (id int)"); err != nil {
		t.Fatal(err)
	}
	s, _ := NewPostgres(pool, table)
	if err := s.Add(ctx, "deposit", "", time.Time{}); err == nil {
		t.Error("add should fail")
	}
	if _, err := s.List(ctx); err == nil {
		t.Error("list should fail")
	}
	if err := s.Remove(ctx, "deposit"); err == nil {
		t.Error("remove should fail")
	}
}
