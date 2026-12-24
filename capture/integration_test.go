package capture

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DCchoudhury15/isowatch/checker"
	"github.com/DCchoudhury15/isowatch/history"
)

// These tests need a real PostgreSQL 18 server. Example:
//
//	docker run -d -p 55432:5432 -e POSTGRES_PASSWORD=postgres postgres:18
//	ISOWATCH_TEST_DSN=postgres://postgres:postgres@localhost:55432/postgres go test ./capture/
func testDSN() string { return os.Getenv("ISOWATCH_TEST_DSN") }

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testDSN()
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 32
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// table creates a fresh table with a unique name and returns that name.
func table(t *testing.T, pool *pgxpool.Pool, columns string) string {
	t.Helper()
	name := fmt.Sprintf("iw_%d", rand.Int63())
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf("CREATE TABLE %s (%s)", name, columns)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+name) })
	return name
}

type collected struct {
	mu        sync.Mutex
	anomalies []checker.Anomaly
	sink      *CheckerSink
}

func (c *collected) all() []checker.Anomaly {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]checker.Anomaly(nil), c.anomalies...)
}

func monitor(t *testing.T, pool *pgxpool.Pool, tables ...string) (*Monitor, *collected) {
	t.Helper()
	col := &collected{}
	col.sink = NewCheckerSink(checker.Options{Window: 10 * time.Minute}, func(a checker.Anomaly) {
		col.mu.Lock()
		col.anomalies = append(col.anomalies, a)
		col.mu.Unlock()
	})
	t.Cleanup(col.sink.Close)
	m, err := New(context.Background(), pool, Config{Tables: tables, Sink: col.sink, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	return m, col
}

func kinds(as []checker.Anomaly) map[checker.Kind]int {
	out := map[checker.Kind]int{}
	for _, a := range as {
		out[a.Kind]++
	}
	return out
}

func TestTransparentResults(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, owner text, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1,'ann',100),(2,'bob',50)", acct)); err != nil {
		t.Fatal(err)
	}
	m, _ := monitor(t, pool, acct)
	tx, err := m.Begin(ctx, pool, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	// QueryRow + Scan
	var owner string
	var bal int
	if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT owner, balance FROM %s WHERE id = $1", acct), 1).Scan(&owner, &bal); err != nil {
		t.Fatal(err)
	}
	if owner != "ann" || bal != 100 {
		t.Fatalf("got %s %d", owner, bal)
	}
	// ErrNoRows
	if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT owner FROM %s WHERE id = 99", acct)).Scan(&owner); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("want ErrNoRows, got %v", err)
	}
	// CollectRows into structs by column name sees only the real columns
	type acc struct {
		ID      int
		Owner   string
		Balance int
	}
	rs, err := tx.Query(ctx, fmt.Sprintf("SELECT * FROM %s ORDER BY id", acct))
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rs, pgx.RowToStructByName[acc])
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Owner != "bob" {
		t.Fatalf("got %+v", got)
	}
	// Values and FieldDescriptions hide the extra columns
	rs, err = tx.Query(ctx, fmt.Sprintf("SELECT id, owner FROM %s WHERE id = 1", acct))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(rs.FieldDescriptions()); n != 2 {
		t.Fatalf("want 2 visible columns, got %d", n)
	}
	rs.Next()
	vals, _ := rs.Values()
	rs.Close()
	if len(vals) != 2 {
		t.Fatalf("want 2 values, got %d", len(vals))
	}
	// Exec keeps the real command tag
	tag, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = balance + 1", acct))
	if err != nil {
		t.Fatal(err)
	}
	if tag.String() != "UPDATE 2" {
		t.Fatalf("got tag %q", tag.String())
	}
	// User RETURNING still works
	var newBal int
	if err := tx.QueryRow(ctx, fmt.Sprintf("UPDATE %s SET balance = 7 WHERE id = 2 RETURNING balance", acct)).Scan(&newBal); err != nil || newBal != 7 {
		t.Fatalf("returning: %v %d", err, newBal)
	}
	// Named arguments
	if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = @id", acct), pgx.NamedArgs{"id": 2}).Scan(&newBal); err != nil || newBal != 7 {
		t.Fatalf("named args: %v %d", err, newBal)
	}
	// Transaction control SQL is refused
	if _, err := tx.Exec(ctx, "COMMIT"); !errors.Is(err, ErrTxControl) {
		t.Fatalf("want ErrTxControl, got %v", err)
	}
	if s := m.Stats(); s.Tracked < 6 {
		t.Fatalf("expected tracked statements, got %+v", s)
	}
}

// lostUpdate runs the classic interleaving: both read, A writes and commits,
// then B writes a value computed from its old read.
func lostUpdate(t *testing.T, m *Monitor, pool *pgxpool.Pool, acct string, lock string, iso pgx.TxIsoLevel) (errB error) {
	t.Helper()
	ctx := context.Background()
	a, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso})
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso})
	if err != nil {
		t.Fatal(err)
	}
	var balA, balB int
	if err := a.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = 1 %s", acct, lock)).Scan(&balA); err != nil {
		t.Fatal(err)
	}
	if lock != "" {
		// With FOR UPDATE, B's read must wait for A. Run B in the background.
		done := make(chan error, 1)
		go func() {
			if err := b.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = 1 %s", acct, lock)).Scan(&balB); err != nil {
				done <- err
				return
			}
			_, err := b.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct), balB-30)
			if err == nil {
				err = b.Commit(ctx)
			}
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		if _, err := a.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct), balA+50); err != nil {
			t.Fatal(err)
		}
		if err := a.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return <-done
	}
	if err := b.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)).Scan(&balB); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct), balA+50); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = b.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct), balB-30)
	if err == nil {
		err = b.Commit(ctx)
	} else {
		_ = b.Rollback(ctx)
	}
	return err
}

func TestDetectsLostUpdate(t *testing.T) {
	pool := testPool(t)
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	pool.Exec(context.Background(), fmt.Sprintf("INSERT INTO %s VALUES (1, 100)", acct))
	m, col := monitor(t, pool, acct)

	if err := lostUpdate(t, m, pool, acct, "", pgx.ReadCommitted); err != nil {
		t.Fatal(err)
	}
	var final int
	pool.QueryRow(context.Background(), fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)).Scan(&final)
	if final != 70 {
		t.Fatalf("expected the deposit to be lost (balance 70), got %d", final)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.LostUpdate {
		t.Fatalf("want 1 lost update, got %+v", got)
	}
	if got[0].SkippedVersions != 1 || got[0].Unexpected {
		t.Fatalf("bad details: %+v", got[0])
	}
}

func TestNoFalseAlarmWithForUpdate(t *testing.T) {
	pool := testPool(t)
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	pool.Exec(context.Background(), fmt.Sprintf("INSERT INTO %s VALUES (1, 100)", acct))
	m, col := monitor(t, pool, acct)
	if err := lostUpdate(t, m, pool, acct, "FOR UPDATE", pgx.ReadCommitted); err != nil {
		t.Fatal(err)
	}
	var final int
	pool.QueryRow(context.Background(), fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)).Scan(&final)
	if final != 120 {
		t.Fatalf("FOR UPDATE should keep both changes (120), got %d", final)
	}
	if got := col.all(); len(got) != 0 {
		t.Fatalf("no anomaly expected, got %+v", got)
	}
}

func TestSerializablePreventsAndStaysQuiet(t *testing.T) {
	pool := testPool(t)
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	pool.Exec(context.Background(), fmt.Sprintf("INSERT INTO %s VALUES (1, 100)", acct))
	m, col := monitor(t, pool, acct)
	err := lostUpdate(t, m, pool, acct, "", pgx.Serializable)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("PostgreSQL should reject B with 40001, got %v", err)
	}
	if got := col.all(); len(got) != 0 {
		t.Fatalf("no anomaly expected, got %+v", got)
	}
}

func TestDetectsWriteSkew(t *testing.T) {
	for _, iso := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable} {
		t.Run(string(iso), func(t *testing.T) {
			pool := testPool(t)
			ctx := context.Background()
			docs := table(t, pool, "id text PRIMARY KEY, on_call bool")
			pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES ('alice', true), ('bob', true)", docs))
			m, col := monitor(t, pool, docs)

			leave := func(tx *Tx) int {
				rs, err := tx.Query(ctx, fmt.Sprintf("SELECT id FROM %s WHERE on_call", docs))
				if err != nil {
					t.Fatal(err)
				}
				ids, _ := pgx.CollectRows(rs, pgx.RowTo[string])
				return len(ids)
			}
			a, _ := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso})
			b, _ := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso})
			if leave(a) != 2 || leave(b) != 2 {
				t.Fatal("both should see two doctors on call")
			}
			a.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = 'alice'", docs))
			b.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = 'bob'", docs))
			errA := a.Commit(ctx)
			errB := b.Commit(ctx)

			got := col.all()
			if iso == pgx.Serializable {
				if errA == nil && errB == nil {
					t.Fatal("serializable should reject one of them")
				}
				if len(got) != 0 {
					t.Fatalf("no anomaly expected at serializable, got %+v", got)
				}
				return
			}
			if errA != nil || errB != nil {
				t.Fatalf("both commit at %s: %v %v", iso, errA, errB)
			}
			if len(got) != 1 || got[0].Kind != checker.WriteSkew || got[0].Unexpected {
				t.Fatalf("want 1 expected write skew, got %+v", got)
			}
		})
	}
}

// The same write skew, written the way most apps write it: count the doctors
// still on call, then go off call if there is someone else.
func TestDetectsWriteSkewThroughCount(t *testing.T) {
	for _, iso := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable} {
		t.Run(string(iso), func(t *testing.T) {
			pool := testPool(t)
			ctx := context.Background()
			docs := table(t, pool, "id text PRIMARY KEY, on_call bool")
			pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES ('alice', true), ('bob', true), ('carol', false)", docs))
			m, col := monitor(t, pool, docs)

			onCall := func(tx *Tx) int {
				var n int
				if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE on_call", docs)).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			a, _ := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso})
			b, _ := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso})
			if onCall(a) != 2 || onCall(b) != 2 {
				t.Fatal("both should count two doctors on call")
			}
			a.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = 'alice'", docs))
			b.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = 'bob'", docs))
			errA := a.Commit(ctx)
			errB := b.Commit(ctx)

			got := col.all()
			if iso == pgx.Serializable {
				if errA == nil && errB == nil {
					t.Fatal("serializable should reject one of them")
				}
				if len(got) != 0 {
					t.Fatalf("no anomaly expected at serializable, got %+v", got)
				}
				return
			}
			if errA != nil || errB != nil {
				t.Fatalf("both commit at %s: %v %v", iso, errA, errB)
			}
			if len(got) != 1 || got[0].Kind != checker.WriteSkew || got[0].Unexpected {
				t.Fatalf("want 1 expected write skew, got %+v", got)
			}
		})
	}
}

// PostgreSQL refuses SELECT count(*) ... FOR UPDATE, so the alert says which
// rows to lock first. Doing exactly that must stop the race.
func TestAdviceForACountStopsTheRace(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	docs := table(t, pool, "id text PRIMARY KEY, shift int, on_call bool")
	pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES ('alice', 1, true), ('bob', 1, true), ('carol', 2, true)", docs))
	m, col := monitor(t, pool, docs)
	begin := func() *Tx {
		tx, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	// leave takes who off call if somebody else on the shift stays. lock
	// runs first, when it is not empty.
	leave := func(tx *Tx, who, lock string) error {
		if lock != "" {
			if _, err := tx.Exec(ctx, lock, 1); err != nil {
				return err
			}
		}
		var n int
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE shift = $1 AND on_call", docs), 1).Scan(&n); err != nil {
			return err
		}
		if n > 1 {
			_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = $1", docs), who)
			return err
		}
		return nil
	}
	onCall := func() (n int) {
		if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE shift = 1 AND on_call", docs)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// The bug: both leave.
	a, b := begin(), begin()
	for _, err := range []error{leave(a, "alice", ""), leave(b, "bob", ""), a.Commit(ctx), b.Commit(ctx)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.WriteSkew || onCall() != 0 {
		t.Fatalf("want 1 write skew and nobody on call, got %d on call and %+v", onCall(), got)
	}
	_, rest, _ := strings.Cut(got[0].Fix, `: run "`)
	lock, _, ok := strings.Cut(rest, `" first, in the same transaction`)
	if want := fmt.Sprintf("SELECT 1 FROM %s WHERE shift = $1 AND on_call FOR UPDATE", docs); !ok || lock != want {
		t.Fatalf("the fix should say to run %q first: %s", want, got[0].Fix)
	}

	// The same two transactions, with the statement from the alert.
	if _, err := pool.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = true", docs)); err != nil {
		t.Fatal(err)
	}
	a, b = begin(), begin()
	if err := leave(a, "alice", lock); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if err := leave(b, "bob", lock); err != nil {
			done <- err
			return
		}
		done <- b.Commit(ctx)
	}()
	select {
	case err := <-done:
		t.Fatalf("B must wait for A, but it finished (%v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := onCall(); n != 1 {
		t.Fatalf("%d on call after the fix, want 1", n)
	}
	if got := col.all(); len(got) != 1 {
		t.Fatalf("no new anomaly expected after the fix, got %+v", got[1:])
	}
}

// Counting rows and then touching only rows nobody else changed is not an
// anomaly, and the aggregate tracking must stay quiet about it.
func TestCountWithoutConflictStaysQuiet(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	docs := table(t, pool, "id text PRIMARY KEY, on_call bool")
	pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES ('alice', true), ('bob', true), ('carol', false)", docs))
	m, col := monitor(t, pool, docs)

	for i, who := range []string{"alice", "bob"} {
		tx, _ := m.Begin(ctx, pool, pgx.TxOptions{})
		var n int
		// A parameter in WHERE is used twice: by the count and by the hidden subquery.
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE on_call = $1", docs), true).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if want := 2 - i; n != want { // alice went off call first
			tx.Rollback(ctx)
			t.Fatalf("count = %d, want %d", n, want)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = NOT on_call WHERE id = $1", docs), who); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := col.all(); len(got) != 0 {
		t.Fatalf("one after the other is serializable, got %+v", got)
	}
	if s := m.Stats(); s.Untracked != 0 {
		t.Fatalf("count(*) should be tracked now, stats %+v", s)
	}
}

func TestSavepointRollbackForgetsWrites(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 100), (2, 100)", acct))

	var txns []*history.Txn
	m, err := New(ctx, pool, Config{Tables: []string{acct}, KeyMode: RawKeys, Sink: SinkFunc(func(_ context.Context, x *history.Txn) { txns = append(txns, x) })})
	if err != nil {
		t.Fatal(err)
	}
	err = m.Do(ctx, pool, pgx.TxOptions{}, func(tx *Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = 1 WHERE id = 1", acct)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT s1"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = 2 WHERE id = 2", acct)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT s1")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(txns) != 1 || len(txns[0].Writes) != 1 || txns[0].Writes[0].NewKey != "1" {
		t.Fatalf("only the write to row 1 survived, got %+v", txns)
	}
}

// TestLostWritesMatchTheMoney is the accuracy test. Many workers add 1 to the
// same counter with a read-then-write pattern at read committed. Every lost
// update makes the final value smaller. IsoWatch must count exactly the
// number of writes that were lost.
func TestLostWritesMatchTheMoney(t *testing.T) {
	cases := []struct {
		name string
		lock string
	}{
		{"buggy read then write", ""},
		{"fixed with FOR UPDATE", "FOR UPDATE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool := testPool(t)
			ctx := context.Background()
			ctr := table(t, pool, "id int PRIMARY KEY, n int")
			pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", ctr))
			m, col := monitor(t, pool, ctr)

			const workers, each = 16, 40
			var committed atomic.Int64
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < each; i++ {
						err := m.Do(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx *Tx) error {
							var n int
							if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = 1 %s", ctr, c.lock)).Scan(&n); err != nil {
								return err
							}
							_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = $1 WHERE id = 1", ctr), n+1)
							return err
						})
						if err != nil {
							t.Error(err)
							return
						}
						committed.Add(1)
					}
				}()
			}
			wg.Wait()
			var final int64
			pool.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = 1", ctr)).Scan(&final)
			lostInDB := committed.Load() - final
			lostSeen := int64(col.sink.Checker().LostWrites())
			t.Logf("committed=%d final=%d lost(db)=%d lost(isowatch)=%d anomalies=%v",
				committed.Load(), final, lostInDB, lostSeen, kinds(col.all()))

			if lostSeen != lostInDB {
				t.Fatalf("IsoWatch counted %d lost writes, the database lost %d", lostSeen, lostInDB)
			}
			if lostInDB > 0 && len(col.all()) == 0 {
				t.Fatal("writes were lost but no anomaly was reported")
			}
			if lostInDB == 0 && len(col.all()) != 0 {
				t.Fatalf("no writes lost, but anomalies reported: %+v", col.all())
			}
			for _, a := range col.all() {
				if a.Kind != checker.LostUpdate {
					t.Fatalf("only lost updates are possible here, got %s", a.Kind)
				}
			}
			if c.lock != "" && lostInDB != 0 {
				t.Fatalf("FOR UPDATE must not lose writes, lost %d", lostInDB)
			}
		})
	}
}

// TestNoFalsePositivesUnderSerializable runs a random multi-row workload at
// serializable. PostgreSQL guarantees no anomalies, so IsoWatch must report
// none.
func TestNoFalsePositivesUnderSerializable(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	for i := 1; i <= 5; i++ {
		pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES ($1, 1000)", acct), i)
	}
	m, col := monitor(t, pool, acct)
	var ok, retried atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for i := 0; i < 40; i++ {
				from, to := 1+r.Intn(5), 1+r.Intn(5)
				err := m.Do(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx *Tx) error {
					var a, b int
					if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct), from).Scan(&a); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct), to).Scan(&b); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = $2", acct), a-1, from); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = balance + 1 WHERE id = $1", acct), to)
					return err
				})
				var pgErr *pgconn.PgError
				switch {
				case err == nil:
					ok.Add(1)
				case errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01"):
					retried.Add(1)
				default:
					t.Error(err)
					return
				}
			}
		}(int64(w))
	}
	wg.Wait()
	t.Logf("committed=%d rejected-by-postgres=%d anomalies=%d", ok.Load(), retried.Load(), len(col.all()))
	if got := col.all(); len(got) != 0 {
		t.Fatalf("serializable must produce no anomalies, got %d: %s", len(got), got[0].Summary)
	}
	if ok.Load() == 0 {
		t.Fatal("nothing committed")
	}
}

// TestProtectionStopsLosses runs the buggy counter twice. In phase one,
// IsoWatch sees lost updates and protects the "incr" transactions. In phase
// two the same buggy code runs at SERIALIZABLE with retries, so nothing is
// lost and nothing is reported.
func TestProtectionStopsLosses(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	ctr := table(t, pool, "id int PRIMARY KEY, n int")
	pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", ctr))

	var mon *Monitor
	var mu sync.Mutex
	var anomalies []checker.Anomaly
	sink := NewCheckerSink(checker.Options{Window: 10 * time.Minute}, func(a checker.Anomaly) {
		mu.Lock()
		anomalies = append(anomalies, a)
		mu.Unlock()
		mon.ProtectFrom(a)
	})
	defer sink.Close()
	mon, err := New(ctx, pool, Config{Tables: []string{ctr}, Sink: sink, MaxRetries: 200})
	if err != nil {
		t.Fatal(err)
	}

	incr := func(tx *Tx) error {
		var n int
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = 1", ctr)).Scan(&n); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = $1 WHERE id = 1", ctr), n+1)
		return err
	}
	run := func() int64 {
		var ok atomic.Int64
		var wg sync.WaitGroup
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 40; i++ {
					if err := mon.Do(ctx, pool, pgx.TxOptions{}, incr, WithName("incr")); err != nil {
						t.Error(err)
						return
					}
					ok.Add(1)
				}
			}()
		}
		wg.Wait()
		return ok.Load()
	}
	value := func() int64 {
		var n int64
		pool.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = 1", ctr)).Scan(&n)
		return n
	}

	c1 := run()
	v1 := value()
	mu.Lock()
	a1 := len(anomalies)
	mu.Unlock()
	if a1 == 0 || !mon.IsProtected("incr") {
		t.Fatalf("phase one should find anomalies and protect incr (anomalies=%d protected=%v)", a1, mon.Protected())
	}
	t.Logf("phase 1: committed=%d value=%d lost=%d anomalies=%d", c1, v1, c1-v1, a1)

	c2 := run()
	v2 := value()
	mu.Lock()
	a2 := len(anomalies) - a1
	mu.Unlock()
	t.Logf("phase 2: committed=%d gained=%d lost=%d new anomalies=%d retries=%d", c2, v2-v1, c2-(v2-v1), a2, mon.Stats().Retried)
	if v2-v1 != c2 {
		t.Fatalf("protected phase lost %d increments", c2-(v2-v1))
	}
	if a2 != 0 {
		t.Fatalf("protected phase reported %d anomalies", a2)
	}
	if lost := int64(sink.Checker().LostWrites()); lost != c1-v1 {
		t.Fatalf("IsoWatch counted %d lost writes, database lost %d", lost, c1-v1)
	}
}

func TestNamesReachTheSpan(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, n int")
	pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct))
	var got *history.Txn
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: SinkFunc(func(_ context.Context, x *history.Txn) { got = x })})
	if err != nil {
		t.Fatal(err)
	}
	m.Protect("pay")
	err = m.Do(ctx, pool, pgx.TxOptions{}, func(tx *Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = 1 WHERE id = 1", acct))
		return err
	}, WithName("pay"))
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Name != "pay" || got.Isolation != "serializable" {
		t.Fatalf("protected name must run serializable, got %+v", got)
	}
}

func TestProtectReportsOnlyNewNames(t *testing.T) {
	m := &Monitor{}
	if got := m.Protect("a", "b", ""); len(got) != 2 {
		t.Fatalf("first time: %v", got)
	}
	if got := m.Protect("a", "c"); len(got) != 1 || got[0] != "c" {
		t.Fatalf("second time: %v", got)
	}
	if p := m.Protected(); len(p) != 3 {
		t.Fatalf("protected = %v", p)
	}
	m.Unprotect("a")
	if m.IsProtected("a") || !m.IsProtected("b") {
		t.Fatal("unprotect failed")
	}
}

// Every transaction names its cluster: the system identifier by default,
// or Config.Source.
func TestTransactionsCarryTheClusterID(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 100)", acct)); err != nil {
		t.Fatal(err)
	}
	var sysID string
	if err := pool.QueryRow(ctx, "SELECT system_identifier::text FROM pg_control_system()").Scan(&sysID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ configured, want string }{{"", sysID}, {"staging", "staging"}} {
		var mu sync.Mutex
		var got []string
		sink := SinkFunc(func(_ context.Context, txn *history.Txn) {
			mu.Lock()
			got = append(got, txn.Source)
			mu.Unlock()
		})
		m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink, Source: c.configured})
		if err != nil {
			t.Fatal(err)
		}
		if m.Source() != c.want {
			t.Fatalf("Source() = %q, want %q", m.Source(), c.want)
		}
		err = m.Do(ctx, pool, pgx.TxOptions{}, func(tx *Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = balance + 1 WHERE id = 1", acct))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Wrap(pool).Exec(ctx, fmt.Sprintf("UPDATE %s SET balance = balance + 1 WHERE id = 1", acct)); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if len(got) != 2 || got[0] != c.want || got[1] != c.want {
			t.Fatalf("configured %q: sources %q, want %q twice", c.configured, got, c.want)
		}
		mu.Unlock()
	}
}

// A transaction that reads many rows records at most MaxReads of them, for
// plain selects and for aggregates, and is counted in Stats.ReadsCut.
func TestMaxReadsCapsTheHistory(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s SELECT g, 0 FROM generate_series(1, 50) g", acct)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		max, want int
		cut       int64
	}{{10, 10, 1}, {-1, 50, 0}, {0, 50, 0}} {
		var mu sync.Mutex
		var reads []int
		sink := SinkFunc(func(_ context.Context, txn *history.Txn) {
			mu.Lock()
			reads = append(reads, len(txn.Reads))
			mu.Unlock()
		})
		m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink, MaxReads: c.max})
		if err != nil {
			t.Fatal(err)
		}
		queries := []struct {
			sql  string
			rows int // rows the app gets back
		}{
			{"SELECT id, balance FROM %s", 50},
			{"SELECT count(*) FROM %s WHERE balance = 0", 1},
		}
		for _, q := range queries {
			err := m.Do(ctx, pool, pgx.TxOptions{}, func(tx *Tx) error {
				rows, err := tx.Query(ctx, fmt.Sprintf(q.sql, acct))
				if err != nil {
					return err
				}
				n := 0
				for rows.Next() {
					n++
				}
				if n != q.rows {
					t.Errorf("%s: the app must still get %d rows, got %d", q.sql, q.rows, n)
				}
				return rows.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		mu.Lock()
		if len(reads) != 2 || reads[0] != c.want || reads[1] != c.want {
			t.Fatalf("MaxReads %d: recorded reads %v, want %d for both", c.max, reads, c.want)
		}
		mu.Unlock()
		if got := m.Stats().ReadsCut; got != 2*c.cut {
			t.Fatalf("MaxReads %d: ReadsCut = %d, want %d", c.max, got, 2*c.cut)
		}
	}
}

// waitForLockWait waits until a session running a statement on the given
// table is blocked on a lock. Tests of other packages may use the same
// server at the same time, so the table name picks this test's session.
func waitForLockWait(t *testing.T, pool *pgxpool.Pool, table string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		var n int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND strpos(query, $1) > 0", table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no session ever waited for a lock")
}

// staleCount runs Gitea's comment path in two transactions at once: add a
// comment, then UPDATE issue SET num_comments = (SELECT count(*) ...). B's
// UPDATE waits for A's lock on the issue row. With lockFirst, both lock
// the issue row before anything else, which is the fix. It returns the
// stored count and the number of comments.
func staleCount(t *testing.T, m *Monitor, pool *pgxpool.Pool, issue, comment string, iso pgx.TxIsoLevel, lockFirst bool) (stored, real int, errB error) {
	t.Helper()
	ctx := context.Background()
	add := fmt.Sprintf("INSERT INTO %s (issue_id, body) VALUES ($1, 'hi')", comment)
	recount := fmt.Sprintf(`UPDATE %s SET num_comments = (SELECT count(*) FROM %s WHERE issue_id = $1) WHERE id = $1`, issue, comment)
	lock := fmt.Sprintf("SELECT num_comments FROM %s WHERE id = $1 FOR UPDATE", issue)
	a, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso}, WithName("comment"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: iso}, WithName("comment"))
	if err != nil {
		t.Fatal(err)
	}
	if lockFirst {
		if _, err := a.Exec(ctx, lock, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Exec(ctx, add, 1); err != nil {
		t.Fatal(err)
	}
	if !lockFirst {
		if _, err := b.Exec(ctx, add, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Exec(ctx, recount, 1); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if lockFirst {
			if _, err := b.Exec(ctx, lock, 1); err != nil {
				done <- err
				return
			}
			if _, err := b.Exec(ctx, add, 1); err != nil {
				done <- err
				return
			}
		}
		_, err := b.Exec(ctx, recount, 1)
		done <- err
	}()
	waitForLockWait(t, pool, issue)
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if errB = <-done; errB == nil {
		errB = b.Commit(ctx)
	} else {
		_ = b.Rollback(ctx)
	}
	if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT num_comments, (SELECT count(*) FROM %s WHERE issue_id = 1) FROM %s WHERE id = 1", comment, issue)).Scan(&stored, &real); err != nil {
		t.Fatal(err)
	}
	return stored, real, errB
}

func countTables(t *testing.T, pool *pgxpool.Pool) (issue, comment string) {
	t.Helper()
	issue = table(t, pool, "id int PRIMARY KEY, num_comments int NOT NULL DEFAULT 0")
	comment = table(t, pool, "id serial PRIMARY KEY, issue_id int NOT NULL, body text")
	if _, err := pool.Exec(context.Background(), fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", issue)); err != nil {
		t.Fatal(err)
	}
	return issue, comment
}

// The Gitea race on a real server: the second count cannot see the first
// comment, then overwrites the first count. IsoWatch sees it from the
// counts' snapshots.
func TestDetectsStaleCount(t *testing.T) {
	pool := testPool(t)
	issue, comment := countTables(t, pool)
	m, col := monitor(t, pool, issue, comment)
	stored, real, errB := staleCount(t, m, pool, issue, comment, pgx.ReadCommitted, false)
	if errB != nil {
		t.Fatal(errB)
	}
	if stored != 1 || real != 2 {
		t.Fatalf("the race did not happen: stored %d, comments %d", stored, real)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.GSingle || !got[0].Phantom || got[0].Unexpected {
		t.Fatalf("want 1 stale count, got %+v", got)
	}
	if want := fmt.Sprintf("Stale value written to public.%s(1)", issue); !strings.HasPrefix(got[0].Summary, want) {
		t.Fatalf("summary: %s", got[0].Summary)
	}
	if s := m.Stats(); s.Untracked != 0 {
		t.Fatalf("every statement should be tracked, stats %+v", s)
	}
}

// Locking the issue row first makes the two run one after the other: the
// count is right and IsoWatch stays quiet.
func TestLockedRecountStaysQuiet(t *testing.T) {
	pool := testPool(t)
	issue, comment := countTables(t, pool)
	m, col := monitor(t, pool, issue, comment)
	stored, real, errB := staleCount(t, m, pool, issue, comment, pgx.ReadCommitted, true)
	if errB != nil {
		t.Fatal(errB)
	}
	if stored != 2 || real != 2 {
		t.Fatalf("stored %d, comments %d", stored, real)
	}
	if got := col.all(); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// At REPEATABLE READ PostgreSQL rejects the second UPDATE, so nothing is
// stored wrong and nothing is reported.
func TestStaleCountRejectedAtRepeatableRead(t *testing.T) {
	pool := testPool(t)
	issue, comment := countTables(t, pool)
	m, col := monitor(t, pool, issue, comment)
	_, _, errB := staleCount(t, m, pool, issue, comment, pgx.RepeatableRead, false)
	var pgErr *pgconn.PgError
	if !errors.As(errB, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("want a serialization failure, got %v", errB)
	}
	if got := col.all(); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// labelTables are Gitea's label, issue and issue_label tables, with label
// 1 and issues 1 and 2. With closed, both issues are closed and neither
// has the label yet; otherwise both are open and have it.
func labelTables(t *testing.T, pool *pgxpool.Pool, closed bool) (label, issue, il string) {
	t.Helper()
	label = table(t, pool, "id int PRIMARY KEY, num_closed_issues int NOT NULL DEFAULT 0")
	issue = table(t, pool, "id int PRIMARY KEY, is_closed bool NOT NULL")
	il = table(t, pool, "id serial PRIMARY KEY, issue_id int NOT NULL, label_id int NOT NULL")
	qs := []string{fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", label)}
	if closed {
		qs = append(qs, fmt.Sprintf("INSERT INTO %s VALUES (1, true), (2, true)", issue))
	} else {
		qs = append(qs, fmt.Sprintf("INSERT INTO %s VALUES (1, false), (2, false)", issue),
			fmt.Sprintf("INSERT INTO %s (issue_id, label_id) VALUES (1, 1), (2, 1)", il))
	}
	for _, q := range qs {
		if _, err := pool.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return label, issue, il
}

// staleLabelCount runs Gitea's label path in two transactions at once.
// With closing, A closes issue 1 and B issue 2; otherwise A adds the label
// to issue 1 and B to issue 2. Then each recounts the label's closed
// issues with a join, B's UPDATE waiting for A's lock on the label row.
// With lockFirst both lock the label row before anything else. It returns
// the stored count and the real one.
func staleLabelCount(t *testing.T, m *Monitor, pool *pgxpool.Pool, label, issue, il string, closing, lockFirst bool) (stored, real int) {
	t.Helper()
	ctx := context.Background()
	change := fmt.Sprintf("UPDATE %s SET is_closed = true WHERE id = $1", issue)
	if !closing {
		change = fmt.Sprintf("INSERT INTO %s (issue_id, label_id) VALUES ($1, 1)", il)
	}
	count := fmt.Sprintf(`SELECT count(*) FROM %[1]s INNER JOIN %[2]s ON %[1]s.issue_id = %[2]s.id WHERE %[2]s.is_closed = $1 AND %[1]s.label_id = $2`, il, issue)
	recount := fmt.Sprintf(`UPDATE %s SET num_closed_issues = (%s) WHERE id = $3`, label, count)
	lock := fmt.Sprintf("SELECT num_closed_issues FROM %s WHERE id = 1 FOR UPDATE", label)
	a, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, WithName("label"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Begin(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, WithName("label"))
	if err != nil {
		t.Fatal(err)
	}
	if lockFirst {
		if _, err := a.Exec(ctx, lock); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Exec(ctx, change, 1); err != nil {
		t.Fatal(err)
	}
	if !lockFirst {
		if _, err := b.Exec(ctx, change, 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Exec(ctx, recount, true, 1, 1); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if lockFirst {
			if _, err := b.Exec(ctx, lock); err != nil {
				done <- err
				return
			}
			if _, err := b.Exec(ctx, change, 2); err != nil {
				done <- err
				return
			}
		}
		_, err := b.Exec(ctx, recount, true, 1, 1)
		done <- err
	}()
	waitForLockWait(t, pool, label)
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	q := fmt.Sprintf("SELECT num_closed_issues, (%s) FROM %s WHERE id = 1", strings.ReplaceAll(strings.ReplaceAll(count, "$1", "true"), "$2", "1"), label)
	if err := pool.QueryRow(ctx, q).Scan(&stored, &real); err != nil {
		t.Fatal(err)
	}
	return stored, real
}

// Gitea's closed issue count of a label, on a real server: two issues of
// the label closed at once, and each count misses the other one. The
// count's join lists the label's issues whether closed or not, so the
// issue the other transaction closed is a row it read and that changed.
func TestDetectsStaleJoinCountOnClose(t *testing.T) {
	pool := testPool(t)
	label, issue, il := labelTables(t, pool, false)
	m, col := monitor(t, pool, label, issue, il)
	stored, real := staleLabelCount(t, m, pool, label, issue, il, true, false)
	if stored != 1 || real != 2 {
		t.Fatalf("the race did not happen: stored %d, closed %d", stored, real)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.GSingle || got[0].Phantom || got[0].Unexpected {
		t.Fatalf("want 1 stale count, got %+v", got)
	}
	if want := fmt.Sprintf("Stale value written to public.%s(1): ", label); !strings.HasPrefix(got[0].Summary, want) || !strings.Contains(got[0].Summary, issue) {
		t.Fatalf("summary: %s", got[0].Summary)
	}
	if s := m.Stats(); s.Untracked != 0 {
		t.Fatalf("every statement should be tracked, stats %+v", s)
	}
}

// The same count when the label is added to two closed issues at once:
// each count misses the other's new issue_label row, a read by condition
// on the join's driving table.
func TestDetectsStaleJoinCountOnLabel(t *testing.T) {
	pool := testPool(t)
	label, issue, il := labelTables(t, pool, true)
	m, col := monitor(t, pool, label, issue, il)
	stored, real := staleLabelCount(t, m, pool, label, issue, il, false, false)
	if stored != 1 || real != 2 {
		t.Fatalf("the race did not happen: stored %d, labeled %d", stored, real)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.GSingle || !got[0].Phantom || got[0].Unexpected {
		t.Fatalf("want 1 stale count, got %+v", got)
	}
	if want := fmt.Sprintf("Stale value written to public.%s(1)", label); !strings.HasPrefix(got[0].Summary, want) {
		t.Fatalf("summary: %s", got[0].Summary)
	}
}

// Locking the label row first makes both runs take turns: the counts are
// right and IsoWatch stays quiet.
func TestLockedJoinRecountStaysQuiet(t *testing.T) {
	for _, closing := range []bool{true, false} {
		pool := testPool(t)
		label, issue, il := labelTables(t, pool, !closing)
		m, col := monitor(t, pool, label, issue, il)
		stored, real := staleLabelCount(t, m, pool, label, issue, il, closing, true)
		if stored != 2 || real != 2 {
			t.Fatalf("closing %v: stored %d, real %d", closing, stored, real)
		}
		if got := col.all(); len(got) != 0 {
			t.Fatalf("closing %v: got %+v", closing, got)
		}
	}
}

// A lost update whose write is inside WITH: both read the balance, then
// write it through WITH u AS (UPDATE ...). The main query is a SELECT
// (as Listmonk writes them) or an INSERT into a ledger.
// A statement that returns several rows repeats its lists of rows in each
// of them. They are recorded once, not once per row.
func TestListsRecordedOncePerStatement(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, n int NOT NULL")
	item := table(t, pool, "id int PRIMARY KEY, g int NOT NULL")
	ledger := table(t, pool, "id serial PRIMARY KEY, acct_id int")
	for _, s := range []string{
		fmt.Sprintf("INSERT INTO %s VALUES (1, 0), (2, 0)", acct),
		fmt.Sprintf("INSERT INTO %s VALUES (1, 1), (2, 1), (3, 1)", item),
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var got []*history.Txn
	m, err := New(ctx, pool, Config{Tables: []string{acct, item, ledger}, KeyMode: RawKeys,
		Sink: SinkFunc(func(_ context.Context, x *history.Txn) { mu.Lock(); got = append(got, x); mu.Unlock() })})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sql           string
		reads, writes int
	}{
		// Two rows updated; the count's list of 3 item rows comes in both.
		{fmt.Sprintf("UPDATE %s SET n = (SELECT count(*) FROM %s WHERE g = 1) WHERE id IN (1, 2)", acct, item), 3, 2},
		// Two ledger rows inserted; the list of the 2 acct rows written
		// inside WITH comes in both.
		{fmt.Sprintf("WITH u AS (UPDATE %s SET n = n + 1 WHERE id IN (1, 2) RETURNING id) INSERT INTO %s (acct_id) SELECT id FROM u", acct, ledger), 0, 4},
	} {
		mu.Lock()
		got = nil
		mu.Unlock()
		if err := m.Do(ctx, pool, pgx.TxOptions{}, func(tx *Tx) error { _, err := tx.Exec(ctx, c.sql); return err }); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if len(got) != 1 || len(got[0].Reads) != c.reads || len(got[0].Writes) != c.writes {
			mu.Unlock()
			t.Fatalf("%s:\n got %+v, want %d reads and %d writes", c.sql, got, c.reads, c.writes)
		}
		mu.Unlock()
	}
}

func TestLostUpdateThroughWith(t *testing.T) {
	for _, main := range []string{"select", "insert"} {
		t.Run(main, func(t *testing.T) {
			pool := testPool(t)
			acct := table(t, pool, "id int PRIMARY KEY, balance int NOT NULL")
			ledger := table(t, pool, "id serial PRIMARY KEY, acct_id int, amount int")
			if _, err := pool.Exec(context.Background(), fmt.Sprintf("INSERT INTO %s VALUES (1, 100)", acct)); err != nil {
				t.Fatal(err)
			}
			m, col := monitor(t, pool, acct, ledger)
			ctx := context.Background()
			write := fmt.Sprintf("WITH u AS (UPDATE %s SET balance = $1 WHERE id = 1 RETURNING id) SELECT id FROM u", acct)
			if main == "insert" {
				write = fmt.Sprintf("WITH u AS (UPDATE %s SET balance = $1 WHERE id = 1 RETURNING id) INSERT INTO %s (acct_id, amount) SELECT id, 10 FROM u", acct, ledger)
			}
			run := func(tx *Tx, balance int) {
				t.Helper()
				if main == "select" {
					var id int
					if err := tx.QueryRow(ctx, write, balance).Scan(&id); err != nil || id != 1 {
						t.Fatalf("id %d, %v", id, err)
					}
					return
				}
				if _, err := tx.Exec(ctx, write, balance); err != nil {
					t.Fatal(err)
				}
			}
			read := fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)
			a, _ := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("deposit"))
			b, _ := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("deposit"))
			var ba, bb int
			if err := a.QueryRow(ctx, read).Scan(&ba); err != nil {
				t.Fatal(err)
			}
			if err := b.QueryRow(ctx, read).Scan(&bb); err != nil {
				t.Fatal(err)
			}
			run(a, ba+10)
			if err := a.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			run(b, bb+20)
			if err := b.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			got := col.all()
			if len(got) != 1 || got[0].Kind != checker.LostUpdate {
				t.Fatalf("want 1 lost update, got %+v", got)
			}
			if s := m.Stats(); s.Untracked != 0 {
				t.Fatalf("every statement should be tracked, stats %+v", s)
			}
		})
	}
}

// MERGE is tracked like UPDATE. Two deposits read the balance and write it
// back through MERGE; the second one loses the first, and IsoWatch sees it.
// A MERGE row left alone (DO NOTHING) is not a write.
func TestLostUpdateThroughMerge(t *testing.T) {
	pool := testPool(t)
	acct := table(t, pool, "id int PRIMARY KEY, balance int NOT NULL")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 100)", acct)); err != nil {
		t.Fatal(err)
	}
	m, col := monitor(t, pool, acct)
	read := fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)
	merge := fmt.Sprintf("MERGE INTO %s a USING (VALUES (1, $1::int)) s (id, b) ON a.id = s.id "+
		"WHEN MATCHED THEN UPDATE SET balance = s.b WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.b)", acct)
	a, _ := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("deposit"))
	b, _ := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("deposit"))
	var ba, bb int
	if err := a.QueryRow(ctx, read).Scan(&ba); err != nil {
		t.Fatal(err)
	}
	if err := b.QueryRow(ctx, read).Scan(&bb); err != nil {
		t.Fatal(err)
	}
	tag, err := a.Exec(ctx, merge, ba+10)
	if err != nil || tag.String() != "MERGE 1" {
		t.Fatalf("tag %q, %v", tag, err)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Exec(ctx, merge, bb+20); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.LostUpdate {
		t.Fatalf("want 1 lost update, got %+v", got)
	}

	// DO NOTHING changes no row: no write, and no rows for the app.
	c, _ := m.Begin(ctx, pool, pgx.TxOptions{})
	rows, err := c.Query(ctx, fmt.Sprintf("MERGE INTO %s a USING (VALUES (1)) s (id) ON a.id = s.id WHEN MATCHED THEN DO NOTHING", acct))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		t.Fatal("MERGE without RETURNING returned a row")
	}
	rows.Close()
	if err := c.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if s := m.Stats(); s.Untracked != 0 {
		t.Fatalf("every statement should be tracked, stats %+v", s)
	}
}

// Write skew through GROUP BY: both doctors on call are counted per shift,
// and each one goes off call because the count was 2.
func TestWriteSkewThroughGroupBy(t *testing.T) {
	pool := testPool(t)
	doctors := table(t, pool, "id int PRIMARY KEY, shift text NOT NULL, on_call bool NOT NULL")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 'night', true), (2, 'night', true)", doctors)); err != nil {
		t.Fatal(err)
	}
	m, col := monitor(t, pool, doctors)
	count := fmt.Sprintf("SELECT shift, count(*) FROM %s WHERE on_call GROUP BY shift ORDER BY shift", doctors)
	onCall := func(tx *Tx) int {
		t.Helper()
		rows, err := tx.Query(ctx, count)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var shift string
			if err := rows.Scan(&shift, &n); err != nil {
				t.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a, _ := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("off call"))
	b, _ := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("off call"))
	if onCall(a) != 2 || onCall(b) != 2 {
		t.Fatal("both should see two doctors on call")
	}
	off := fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = $1", doctors)
	if _, err := a.Exec(ctx, off, 1); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Exec(ctx, off, 2); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.WriteSkew {
		t.Fatalf("want 1 write skew, got %+v", got)
	}
	if s := m.Stats(); s.Untracked != 0 {
		t.Fatalf("every statement should be tracked, stats %+v", s)
	}
}

// book runs two bookings of room 5 on day 7, each checked with NOT EXISTS.
// With overlap, both start before either commits; without, b starts after
// a committed.
func book(t *testing.T, m *Monitor, pool *pgxpool.Pool, booking string, overlap bool) (rows int) {
	t.Helper()
	ctx := context.Background()
	q := fmt.Sprintf("INSERT INTO %s (id, room, day) SELECT $1, $2, $3 WHERE NOT EXISTS (SELECT 1 FROM %s WHERE room = $2 AND day = $3)", booking, booking)
	run := func(tx *Tx, id int) {
		if _, err := tx.Exec(ctx, q, id, 5, 7); err != nil {
			t.Fatal(err)
		}
	}
	a, err := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("book"))
	if err != nil {
		t.Fatal(err)
	}
	run(a, 1)
	if !overlap {
		if err := a.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	b, err := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("book"))
	if err != nil {
		t.Fatal(err)
	}
	run(b, 2)
	if overlap {
		if err := a.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s", booking)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// Two bookings checked with NOT EXISTS at the same time both find nothing
// and both insert. Each check missed the other's row: a write skew through
// a read by condition. One after the other, the second finds the first and
// inserts nothing, and nothing is reported.
func TestDoubleBookingThroughNotExists(t *testing.T) {
	pool := testPool(t)
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	m, col := monitor(t, pool, booking)
	if n := book(t, m, pool, booking, false); n != 1 {
		t.Fatalf("one after the other: %d bookings, want 1", n)
	}
	if got := col.all(); len(got) != 0 {
		t.Fatalf("one after the other: %+v", got)
	}
	if _, err := pool.Exec(context.Background(), "DELETE FROM "+booking); err != nil {
		t.Fatal(err)
	}
	if n := book(t, m, pool, booking, true); n != 2 {
		t.Fatalf("the race did not happen: %d bookings", n)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.WriteSkew || !got[0].Phantom || got[0].Unexpected {
		t.Fatalf("want one write skew through a condition, got %+v", got)
	}
	t.Log(got[0].Summary)
}

// The row an insert guarded by NOT EXISTS writes is listed as the check's
// own row, not as a read, also when it is the first write of the
// transaction (the one that gives its xid).
func TestNotExistsRecordsTheNewRowAsOwn(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	var mu sync.Mutex
	var got []*history.Txn
	m, err := New(ctx, pool, Config{Tables: []string{booking},
		Sink: SinkFunc(func(_ context.Context, x *history.Txn) { mu.Lock(); got = append(got, x); mu.Unlock() })})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := m.Begin(ctx, pool, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	q := fmt.Sprintf("INSERT INTO %s (id, room, day) SELECT $1, $2, $3 WHERE NOT EXISTS (SELECT 1 FROM %s WHERE room = $2 AND day = $3)", booking, booking)
	if _, err := tx.Exec(ctx, q, 1, 5, 7); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("%d transactions", len(got))
	}
	x := got[0]
	if len(x.Reads) != 0 || len(x.Writes) != 1 || len(x.Preds) != 1 {
		t.Fatalf("reads %d, writes %d, conditions %d; want 0, 1, 1", len(x.Reads), len(x.Writes), len(x.Preds))
	}
	own := x.Preds[0].Own
	if len(own) != 1 || own[0].Xmin != x.Writes[0].NewXmin || own[0].Key != x.Writes[0].NewKey {
		t.Fatalf("own rows %+v, want the written row %+v", own, x.Writes[0])
	}
}
