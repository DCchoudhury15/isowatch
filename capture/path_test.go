package capture

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestPathSchemas(t *testing.T) {
	for _, tc := range []struct {
		path, own string
		want      []string
	}{
		{`"$user", public`, "", []string{"public"}},
		{`"$user", public`, "shop", []string{"shop", "public"}},
		{`$user,public`, "shop", []string{"shop", "public"}},
		{`public`, "shop", []string{"public"}},
		{` Tenant1 ,"My, Schema" , "a""b",pg_temp`, "", []string{"tenant1", "My, Schema", `a"b`, "pg_temp"}},
		{`"a"""`, "", []string{`a"`}},
		{`""`, "", nil},
		{``, "", nil},
		{` , `, "", nil},
		{`"not closed`, "", []string{"not closed"}},
	} {
		if got := pathSchemas(tc.path, tc.own); !slices.Equal(got, tc.want) {
			t.Errorf("%q, own schema %q: %q, want %q", tc.path, tc.own, got, tc.want)
		}
	}
}

func TestSamePath(t *testing.T) {
	size := func(m *Monitor) *Monitor { m.paths.size = 8; return m }
	noOwn := size(&Monitor{searchPath: `"$user", public`})
	own := size(&Monitor{searchPath: `"$user", public`, ownSchema: "shop"})
	for _, tc := range []struct {
		m    *Monitor
		path string
		want bool
	}{
		{noOwn, `"$user", public`, true},
		{noOwn, `public`, true}, // Rails: schema_search_path: public
		{noOwn, `"$user",public`, true},
		{noOwn, `tenant1, public`, false},
		{noOwn, `public, tenant1`, false},
		{noOwn, `""`, false},
		{noOwn, ``, false},
		{own, `shop, public`, true},
		{own, `public`, false}, // the role's own schema is not on it
	} {
		for range 2 { // the second time from the cache
			if got := tc.m.SamePath(tc.path); got != tc.want {
				t.Errorf("own schema %q, %q: %v, want %v", tc.m.ownSchema, tc.path, got, tc.want)
			}
		}
	}
}

// access is one way an app can reach the database through IsoWatch, always
// on the same connection.
type access struct {
	name string
	open func(t *testing.T, m *Monitor) session
}

type session struct {
	exec func(sql string) error
	// one runs a query with $1 = 0 that returns one number.
	one func(sql string) (int, error)
	// tx runs fn in a transaction and commits it.
	tx func(fn func(exec func(string) error, one func(string) (int, error)) error) error
}

func accesses() []access {
	sqlSession := func(t *testing.T, m *Monitor, c driver.Connector, prepared bool) session {
		ctx := context.Background()
		db := sql.OpenDB(m.WrapConnector(c))
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		stmts := map[string]*sql.Stmt{}
		one := func(q string, tx *sql.Tx) (n int, err error) {
			switch {
			case !prepared && tx != nil:
				err = tx.QueryRowContext(ctx, q, 0).Scan(&n)
			case !prepared:
				err = db.QueryRowContext(ctx, q, 0).Scan(&n)
			case tx != nil && stmts[q] == nil:
				return 0, fmt.Errorf("prepare %q before the transaction", q)
			case tx != nil:
				err = tx.StmtContext(ctx, stmts[q]).QueryRowContext(ctx, 0).Scan(&n)
			default:
				if stmts[q] == nil {
					if stmts[q], err = db.PrepareContext(ctx, q); err != nil {
						return 0, err
					}
				}
				err = stmts[q].QueryRowContext(ctx, 0).Scan(&n)
			}
			return n, err
		}
		return session{
			exec: func(q string) error { _, err := db.ExecContext(ctx, q); return err },
			one:  func(q string) (int, error) { return one(q, nil) },
			tx: func(fn func(func(string) error, func(string) (int, error)) error) error {
				return m.DoSQL(ctx, db, nil, func(tx *sql.Tx) error {
					return fn(func(q string) error { _, err := tx.ExecContext(ctx, q); return err },
						func(q string) (int, error) { return one(q, tx) })
				})
			},
		}
	}
	connector := func() driver.Connector {
		cfg, err := pgx.ParseConfig(testDSN())
		if err != nil {
			panic(err)
		}
		return stdlib.GetConnector(*cfg)
	}
	return []access{
		{"pgx", func(t *testing.T, m *Monitor) session {
			ctx := context.Background()
			cfg, err := pgxpool.ParseConfig(testDSN())
			if err != nil {
				t.Fatal(err)
			}
			cfg.MaxConns = 1
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			db := m.Wrap(pool)
			type runner interface {
				Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
				QueryRow(context.Context, string, ...any) pgx.Row
			}
			on := func(r runner) (func(string) error, func(string) (int, error)) {
				return func(q string) error { _, err := r.Exec(ctx, q); return err },
					func(q string) (n int, err error) { err = r.QueryRow(ctx, q, 0).Scan(&n); return n, err }
			}
			exec, one := on(db)
			return session{exec: exec, one: one, tx: func(fn func(func(string) error, func(string) (int, error)) error) error {
				return db.Do(ctx, pgx.TxOptions{}, func(tx *Tx) error { return fn(on(tx)) })
			}}
		}},
		{"database/sql", func(t *testing.T, m *Monitor) session { return sqlSession(t, m, connector(), false) }},
		{"database/sql, prepared", func(t *testing.T, m *Monitor) session { return sqlSession(t, m, connector(), true) }},
		// Like lib/pq: a driver that does not tell the search_path.
		{"another driver", func(t *testing.T, m *Monitor) session { return sqlSession(t, m, notPgx{connector()}, false) }},
		{"another driver, prepared", func(t *testing.T, m *Monitor) session { return sqlSession(t, m, notPgx{connector()}, true) }},
		{"driver without queries", func(t *testing.T, m *Monitor) session { return sqlSession(t, m, prepareOnly{connector()}, false) }},
	}
}

// notPgx hides that a connection is pgx's, and nothing else.
type notPgx struct{ driver.Connector }

func (n notPgx) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := n.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return struct {
		driver.Conn
		driver.ConnBeginTx
		driver.ConnPrepareContext
		driver.ExecerContext
		driver.QueryerContext
	}{c, c.(driver.ConnBeginTx), c.(driver.ConnPrepareContext), c.(driver.ExecerContext), c.(driver.QueryerContext)}, nil
}

// An app with a schema for each tenant changes search_path all the time.
// The watched table and a tenant's table have the same name but other
// columns, so rewriting a statement for the wrong one makes it fail. The
// app must always get its rows, and IsoWatch must track the watched table
// whenever the name means that one, and only then.
func TestOtherSearchPath(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	tb := table(t, pool, "id int PRIMARY KEY, v int")
	tenant := tb + "_tenant"
	if _, err := pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %[1]s VALUES (1, 10);
		CREATE SCHEMA %[2]s; CREATE TABLE %[2]s.%[1]s (k int PRIMARY KEY, v int); INSERT INTO %[2]s.%[1]s VALUES (1, 20)`, tb, tenant)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+tenant+" CASCADE") })
	read := fmt.Sprintf("SELECT v FROM %s WHERE v > $1", tb)
	readPublic := fmt.Sprintf("SELECT v FROM public.%s WHERE v > $1", tb)
	setLocal := fmt.Sprintf("SET LOCAL search_path = %s, public", tenant)

	for _, a := range accesses() {
		t.Run(a.name, func(t *testing.T) {
			sink := &txns{}
			m, err := New(ctx, pool, Config{Tables: []string{tb}, Sink: sink, KeyMode: RawKeys})
			if err != nil {
				t.Fatal(err)
			}
			s := a.open(t, m)
			seen := 0
			check := func(what string, one func(string) (int, error), q string, want int) {
				t.Helper()
				if n, err := one(q); err != nil || n != want {
					t.Fatalf("%s: got %d, want %d: %v", what, n, want, err)
				}
			}
			// reported counts the reads recorded since the last call.
			reported := func(what string, reads int) {
				t.Helper()
				got := sink.all()[seen:]
				seen += len(got)
				n := 0
				for _, x := range got {
					n += len(x.Reads)
				}
				if n != reads {
					t.Fatalf("%s: %d reads recorded, want %d: %+v", what, n, reads, got)
				}
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}

			check("at first", s.one, read, 10)
			check("at first, with the schema", s.one, readPublic, 10)
			reported("at first", 2)

			// Twice: the second time every statement is known already.
			for range 2 {
				for _, set := range []string{setLocal, fmt.Sprintf("SELECT set_config('search_path', '%s, public', true)", tenant)} {
					must(s.tx(func(exec func(string) error, one func(string) (int, error)) error {
						must(exec(set))
						check(set, one, read, 20)
						check(set, one, readPublic, 10)
						return nil
					}))
					reported(set, 1) // the one with the schema
					check("after the transaction", s.one, read, 10)
					reported("after the transaction", 1)
				}
			}

			// A rollback to a savepoint undoes the SET.
			must(s.tx(func(exec func(string) error, one func(string) (int, error)) error {
				must(exec("SAVEPOINT s"))
				must(exec(setLocal))
				check("in the savepoint", one, read, 20)
				must(exec("ROLLBACK TO SAVEPOINT s"))
				check("after the savepoint", one, read, 10)
				return nil
			}))
			reported("savepoint", 1)

			// For the whole session.
			must(s.exec(fmt.Sprintf("SET search_path = %s, public", tenant)))
			check("after SET", s.one, read, 20)
			check("after SET, with the schema", s.one, readPublic, 10)
			reported("after SET", 1)
			must(s.exec("RESET search_path"))
			check("after RESET", s.one, read, 10)
			reported("after RESET", 1)

			// The same path, written in another way.
			must(s.exec("SET search_path = public"))
			check("public only", s.one, read, 10)
			reported("public only", 1)

			if c := m.Coverage(); c.Reasons[reasonOtherPath] != 6 || c.Untracked != 6 {
				t.Errorf("the 6 statements on the tenant's table should be in the coverage report: %+v", c)
			}
		})
	}
}
