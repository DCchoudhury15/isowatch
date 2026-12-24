package checker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockDB is a real PostgreSQL with the tables of lockCases, in a schema of
// its own.
func lockDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("set ISOWATCH_TEST_DSN to run this test against a real PostgreSQL")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("iw_lock_%d", os.Getpid())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema+`;
		CREATE TABLE accounts (id int PRIMARY KEY, owner text, balance numeric);
		INSERT INTO accounts VALUES (1, 'ann', 100), (2, 'ann', 50), (3, 'bob', 10);
		CREATE TABLE members (id int PRIMARY KEY, account_id int, user_id int);
		INSERT INTO members VALUES (11, 1, 5), (12, 1, 7);
		CREATE TABLE doctors (id int PRIMARY KEY, shift int, on_call bool);
		INSERT INTO doctors VALUES (1, 1, true), (2, 1, true), (3, 2, false)`); err != nil {
		t.Fatal(err)
	}
	return pool, schema
}

// lockedBy runs sql in a transaction and returns the keys of the rows of
// table that another transaction cannot lock meanwhile.
func lockedBy(pool *pgxpool.Pool, table, sql string, args []any) (string, error) {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return "", err
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	other, err := pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer other.Rollback(ctx)
	rows, err = other.Query(ctx, "SELECT id FROM "+table+" FOR UPDATE SKIP LOCKED")
	if err != nil {
		return "", err
	}
	free, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return "", err
	}
	rows, err = other.Query(ctx, "SELECT id FROM "+table+" WHERE id <> ALL ($1) ORDER BY id", free)
	if err != nil {
		return "", err
	}
	locked, err := pgx.CollectRows(rows, pgx.RowTo[int])
	return strings.Trim(fmt.Sprint(locked), "[]"), err
}

// PostgreSQL must agree with everything lockFor says: the statements it
// suggests are accepted and lock exactly the rows the query read, and what
// it calls refused is refused.
func TestLockForMatchesPostgres(t *testing.T) {
	pool, schema := lockDB(t)
	for _, c := range lockCases {
		t.Run(c.name, func(t *testing.T) {
			sql := strings.ReplaceAll(c.sql, "SCHEMA", schema)
			added := strings.TrimSuffix(sql, ";") + " FOR UPDATE"
			p := lockFor(sql, schema+"."+c.table)

			lock := p.first
			switch p.how {
			case lockAdd:
				lock = added
			case lockHas:
				lock = sql
			}
			if lock != "" {
				got, err := lockedBy(pool, c.table, lock, c.args)
				if err != nil {
					t.Fatalf("PostgreSQL does not accept the advice: %v\n%s", err, lock)
				}
				if got != c.rows {
					t.Fatalf("the advice locks rows %q of %s, the query read %q\n%s", got, c.table, c.rows, lock)
				}
			}

			if p.how != lockBefore {
				return
			}
			got, err := lockedBy(pool, c.table, added, c.args)
			var pgErr *pgconn.PgError
			result := "works"
			switch {
			case errors.As(err, &pgErr) && pgErr.Code == "0A000" && strings.HasPrefix(pgErr.Message, "FOR UPDATE "):
				result = "refused"
			case err != nil:
				t.Fatalf("%v\n%s", err, added)
			case got != c.rows:
				result = "misses rows"
			}
			if result != c.add {
				t.Fatalf("with FOR UPDATE added: %s (%v, locked %q), want %s\n%s", result, err, got, c.add, added)
			}
			if p.why != "" && result != "refused" {
				t.Fatalf("the advice says PostgreSQL refuses %s, but it does not\n%s", p.why, added)
			}
		})
	}
}

// Every aggregate function of PostgreSQL is known, and nothing that is
// taken for a plain function returns more than one value for a row.
func TestAggregatesMatchPostgres(t *testing.T) {
	pool, _ := lockDB(t)
	rows, err := pool.Query(context.Background(), `SELECT DISTINCT proname::text, prokind = 'a' FROM pg_proc
		WHERE pronamespace = 'pg_catalog'::regnamespace AND (prokind IN ('a', 'w') OR proretset)`)
	if err != nil {
		t.Fatal(err)
	}
	var name string
	var aggregate bool
	n := 0
	if _, err := pgx.ForEachRow(rows, []any{&name, &aggregate}, func() error {
		if aggregate {
			n++
		}
		if aggregate && !aggregates[name] {
			t.Errorf("aggregate %s is not known", name)
		}
		if scalars[name] || beforeBracket[name] {
			t.Errorf("%s is not a plain function", name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n < 40 {
		t.Fatalf("only %d aggregates found", n)
	}
}
