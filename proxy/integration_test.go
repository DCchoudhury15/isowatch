package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DCchoudhury15/isowatch/capture"
	"github.com/DCchoudhury15/isowatch/checker"
	"github.com/DCchoudhury15/isowatch/history"
)

// These tests need PostgreSQL 18:
//
//	ISOWATCH_TEST_DSN=postgres://postgres:postgres@localhost:55432/postgres go test ./proxy/

var modes = []pgx.QueryExecMode{
	pgx.QueryExecModeCacheStatement,
	pgx.QueryExecModeCacheDescribe,
	pgx.QueryExecModeDescribeExec,
	pgx.QueryExecModeExec,
	pgx.QueryExecModeSimpleProtocol,
}

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	return dsn
}

// harness runs a proxy in front of the test database.
type harness struct {
	t      *testing.T
	direct *pgxpool.Pool
	mon    *capture.Monitor
	px     *Proxy
	port   uint16 // where apps connect: the proxy, or PgBouncer in front of it

	mu        sync.Mutex
	txns      []*history.Txn
	anomalies []checker.Anomaly
	checker   *capture.CheckerSink
	desyncs   int64 // connections the test makes the proxy close with an error
}

// newHarness creates the tables (name -> columns) and starts a proxy that
// watches them. opts change the proxy's Config before it starts.
func newHarness(t *testing.T, tables map[string]string, opts ...func(*Config)) *harness {
	t.Helper()
	dsn := testDSN(t)
	ctx := context.Background()
	direct, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(direct.Close)
	h := &harness{t: t, direct: direct}
	var names []string
	for name, cols := range tables {
		h.exec(fmt.Sprintf("DROP TABLE IF EXISTS %s; CREATE TABLE %s (%s)", name, name, cols))
		t.Cleanup(func() { _, _ = direct.Exec(context.Background(), "DROP TABLE IF EXISTS "+name) })
		names = append(names, name)
	}
	h.checker = capture.NewCheckerSink(checker.Options{Window: 10 * time.Minute}, func(a checker.Anomaly) {
		h.mu.Lock()
		h.anomalies = append(h.anomalies, a)
		h.mu.Unlock()
	})
	t.Cleanup(h.checker.Close)
	keep := capture.SinkFunc(func(_ context.Context, txn *history.Txn) {
		h.mu.Lock()
		h.txns = append(h.txns, txn)
		h.mu.Unlock()
	})
	h.mon, err = capture.New(ctx, direct, capture.Config{
		Tables: names, Sink: capture.MultiSink{keep, h.checker}, KeyMode: capture.RawKeys,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pcfg := Config{
		Upstream: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))),
		Monitor:  h.mon,
		Logger:   slog.New(slog.NewTextHandler(testLog{t}, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}
	for _, o := range opts {
		o(&pcfg)
	}
	if pgBouncerPlace == pgBouncerUpstream {
		pcfg.Upstream = fmt.Sprintf("127.0.0.1:%d", startPgBouncer(t, pcfg.Upstream))
	}
	h.px, err = New(pcfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.port = uint16(ln.Addr().(*net.TCPAddr).Port)
	go func() { _ = h.px.Serve(ln) }()
	t.Cleanup(func() {
		h.px.Close()
		if d := h.px.Stats().Desyncs; d != h.desyncs {
			t.Errorf("the proxy closed %d connections because of an error, want %d", d, h.desyncs)
		}
	})
	if pgBouncerPlace == pgBouncerInFront {
		// Stopped first (cleanups run last in, first out), so the proxy
		// does not wait for PgBouncer's connections.
		h.port = startPgBouncer(t, fmt.Sprintf("127.0.0.1:%d", h.port))
	}
	return h
}

// testLog sends the proxy's log to the test output.
type testLog struct{ t *testing.T }

func (l testLog) Write(b []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.direct.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatalf("%s: %v", sql, err)
	}
}

// pool connects through the proxy with one query exec mode.
func (h *harness) pool(mode pgx.QueryExecMode) *pgxpool.Pool {
	h.t.Helper()
	cfg, err := pgxpool.ParseConfig(testDSN(h.t))
	if err != nil {
		h.t.Fatal(err)
	}
	cfg.ConnConfig.Host = "127.0.0.1"
	cfg.ConnConfig.Port = h.port
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.TLSConfig = nil
	cfg.ConnConfig.DefaultQueryExecMode = mode
	cfg.MaxConns = 32
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(p.Close)
	return p
}

// directPool connects straight to PostgreSQL with one query exec mode.
func (h *harness) directPool(mode pgx.QueryExecMode) *pgxpool.Pool {
	h.t.Helper()
	cfg, err := pgxpool.ParseConfig(testDSN(h.t))
	if err != nil {
		h.t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = mode
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(p.Close)
	return p
}

func (h *harness) reported() ([]*history.Txn, []checker.Anomaly) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*history.Txn(nil), h.txns...), append([]checker.Anomaly(nil), h.anomalies...)
}

func (h *harness) reset() {
	h.mu.Lock()
	h.txns, h.anomalies = nil, nil
	h.mu.Unlock()
	h.checker.Reset()
}

func kinds(as []checker.Anomaly) map[checker.Kind]int {
	out := map[checker.Kind]int{}
	for _, a := range as {
		out[a.Kind]++
	}
	return out
}

func tableName(prefix string) string { return fmt.Sprintf("%s_%d", prefix, rand.Int63()) }

// TestLostUpdateCountedExactly is the accuracy test through the proxy, in
// every query exec mode: many workers add 1 with a read-then-write pattern.
// IsoWatch must count exactly the writes the database lost.
func TestLostUpdateCountedExactly(t *testing.T) {
	ctr := tableName("px_ctr")
	h := newHarness(t, map[string]string{ctr: "id int PRIMARY KEY, n int"})
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s VALUES (1, 0)", ctr, ctr))
			pool := h.pool(mode)
			ctx := context.Background()
			const workers, each = 16, 30
			var committed atomic.Int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for i := 0; i < each; i++ {
						err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
							var n int
							if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = $1", ctr), 1).Scan(&n); err != nil {
								return err
							}
							_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = $1 WHERE id = $2", ctr), n+1, 1)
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
			close(start)
			wg.Wait()
			var final int64
			if err := h.direct.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = 1", ctr)).Scan(&final); err != nil {
				t.Fatal(err)
			}
			lostInDB := committed.Load() - final
			lostSeen := int64(h.checker.Checker().LostWrites())
			txns, anomalies := h.reported()
			t.Logf("committed=%d final=%d lost(db)=%d lost(isowatch)=%d txns=%d anomalies=%v",
				committed.Load(), final, lostInDB, lostSeen, len(txns), kinds(anomalies))
			if int64(len(txns)) != committed.Load() {
				t.Fatalf("%d transactions committed, %d reported", committed.Load(), len(txns))
			}
			if lostInDB == 0 {
				t.Fatal("no write was lost, so this run proves nothing; the race did not happen")
			}
			if lostSeen != lostInDB {
				t.Fatalf("IsoWatch counted %d lost writes, the database lost %d", lostSeen, lostInDB)
			}
			for _, a := range anomalies {
				if a.Kind != checker.LostUpdate {
					t.Fatalf("only lost updates are possible here, got %s", a.Kind)
				}
			}
		})
	}
}

// TestAtomicUpdateIsQuiet: UPDATE ... SET n = n + 1 never loses a write, so
// IsoWatch must report nothing, in every mode, while still recording.
func TestAtomicUpdateIsQuiet(t *testing.T) {
	ctr := tableName("px_safe")
	h := newHarness(t, map[string]string{ctr: "id int PRIMARY KEY, n int"})
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s VALUES (1, 0)", ctr, ctr))
			pool := h.pool(mode)
			ctx := context.Background()
			var wg sync.WaitGroup
			for w := 0; w < 16; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 20; i++ {
						if _, err := pool.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1", ctr), 1); err != nil {
							t.Error(err)
							return
						}
					}
				}()
			}
			wg.Wait()
			var final int
			h.direct.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = 1", ctr)).Scan(&final)
			txns, anomalies := h.reported()
			if final != 320 {
				t.Fatalf("final = %d, want 320", final)
			}
			if len(txns) != 320 {
				t.Fatalf("%d transactions reported, want 320 (one per statement)", len(txns))
			}
			for _, txn := range txns {
				if len(txn.Writes) != 1 {
					t.Fatalf("each statement writes one row, got %+v", txn.Writes)
				}
			}
			if len(anomalies) != 0 {
				t.Fatalf("false alarm: %v", kinds(anomalies))
			}
		})
	}
}

// TestWriteSkewAcrossTables: two transactions each read two rows in two
// tables and each change a different one. Run step by step on two
// connections, so the skew always happens.
func TestWriteSkewAcrossTables(t *testing.T) {
	a, b := tableName("px_left"), tableName("px_right")
	h := newHarness(t, map[string]string{a: "id int PRIMARY KEY, on_call bool", b: "id int PRIMARY KEY, on_call bool"})
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; DELETE FROM %s; INSERT INTO %s VALUES (1, true); INSERT INTO %s VALUES (1, true)", a, b, a, b))
			pool := h.pool(mode)
			ctx := context.Background()
			c1, _ := pool.Acquire(ctx)
			defer c1.Release()
			c2, _ := pool.Acquire(ctx)
			defer c2.Release()
			opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead}
			t1, err := c1.BeginTx(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t2, err := c2.BeginTx(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			count := func(tx pgx.Tx) int {
				n := 0
				var x, y bool
				if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT on_call FROM %s WHERE id = 1", a)).Scan(&x); err != nil {
					t.Fatal(err)
				}
				if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT on_call FROM %s WHERE id = 1", b)).Scan(&y); err != nil {
					t.Fatal(err)
				}
				if x {
					n++
				}
				if y {
					n++
				}
				return n
			}
			if count(t1) != 2 || count(t2) != 2 {
				t.Fatal("both should see two on call")
			}
			if _, err := t1.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = 1", a)); err != nil {
				t.Fatal(err)
			}
			if _, err := t2.Exec(ctx, fmt.Sprintf("UPDATE %s SET on_call = false WHERE id = 1", b)); err != nil {
				t.Fatal(err)
			}
			if err := t1.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := t2.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			txns, anomalies := h.reported()
			if len(txns) != 2 {
				t.Fatalf("%d transactions reported, want 2", len(txns))
			}
			for _, txn := range txns {
				if txn.Isolation != "repeatable read" {
					t.Fatalf("isolation %q, want repeatable read", txn.Isolation)
				}
			}
			if kinds(anomalies)[checker.WriteSkew] != 1 {
				t.Fatalf("want one write skew, got %v", kinds(anomalies))
			}
		})
	}
}

// TestFailedTransactionsAreNotReported: only transactions PostgreSQL
// committed are reported, and a rollback to a savepoint forgets the
// writes made after it.
func TestFailedTransactionsAreNotReported(t *testing.T) {
	tb := tableName("px_fail")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int"})
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s VALUES (1, 0), (2, 0)", tb, tb))
			pool := h.pool(mode)
			ctx := context.Background()
			upd := fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1", tb)

			// 1. ROLLBACK.
			tx, _ := pool.Begin(ctx)
			if _, err := tx.Exec(ctx, upd, 1); err != nil {
				t.Fatal(err)
			}
			tx.Rollback(ctx)

			// 2. An error, then COMMIT: PostgreSQL answers ROLLBACK.
			c, _ := pool.Acquire(ctx)
			conn := c.Conn()
			if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec(ctx, upd, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec(ctx, "SELECT 1/0"); err == nil {
				t.Fatal("division by zero should fail")
			}
			if _, err := conn.Exec(ctx, "COMMIT"); err != nil {
				t.Fatal(err)
			}

			// 3. A statement without BEGIN that fails.
			if _, err := conn.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = n / 0 WHERE id = $1", tb), 1); err == nil {
				t.Fatal("division by zero should fail")
			}
			c.Release()

			// 4. Savepoint: the write after it is rolled back, the one before
			// it commits.
			tx, _ = pool.Begin(ctx)
			if _, err := tx.Exec(ctx, upd, 1); err != nil {
				t.Fatal(err)
			}
			sp, err := tx.Begin(ctx) // SAVEPOINT
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sp.Exec(ctx, upd, 2); err != nil {
				t.Fatal(err)
			}
			if err := sp.Rollback(ctx); err != nil { // ROLLBACK TO SAVEPOINT
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			txns, _ := h.reported()
			if len(txns) != 1 {
				t.Fatalf("%d transactions reported, want only the savepoint one: %+v", len(txns), txns)
			}
			w := txns[0].Writes
			if len(w) != 1 || w[0].NewKey != "1" {
				t.Fatalf("want only the write to row 1, got %+v", w)
			}
			var n1, n2 int
			h.direct.QueryRow(ctx, fmt.Sprintf("SELECT (SELECT n FROM %s WHERE id = 1), (SELECT n FROM %s WHERE id = 2)", tb, tb)).Scan(&n1, &n2)
			if n1 != 1 || n2 != 0 {
				t.Fatalf("database has n1=%d n2=%d, want 1 and 0", n1, n2)
			}
		})
	}
}

// TestTraceAndNameFromComments: a sqlcommenter comment links the
// transaction to the request's trace and names it.
func TestTraceAndNameFromComments(t *testing.T) {
	tb := tableName("px_trace")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int"})
	const traceID, spanID = "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s VALUES (1, 0)", tb, tb))
			pool := h.pool(mode)
			ctx := context.Background()
			comment := fmt.Sprintf("/*route='%%2Fdeposit',traceparent='00-%s-%s-01'*/", traceID, spanID)
			err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				var n int
				if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = $1 %s", tb, comment), 1).Scan(&n); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = $1 WHERE id = 1 %s", tb, comment), n+1)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			txns, _ := h.reported()
			if len(txns) != 1 {
				t.Fatalf("%d transactions reported, want 1", len(txns))
			}
			got := txns[0]
			if got.TraceID != traceID || got.SpanID != spanID {
				t.Fatalf("trace %s/%s, want %s/%s", got.TraceID, got.SpanID, traceID, spanID)
			}
			if got.Name != "/deposit" {
				t.Fatalf("name %q, want /deposit", got.Name)
			}
			for _, s := range got.Statements {
				if len(s) > 0 && containsAny(s, "traceparent", "/*") {
					t.Fatalf("comments must not be recorded in the statement text: %q", s)
				}
			}
		})
	}
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		for i := 0; i+len(x) <= len(s); i++ {
			if s[i:i+len(x)] == x {
				return true
			}
		}
	}
	return false
}

// TestBatchWithAnErrorInTheMiddle: a pipelined batch where one statement
// fails. PostgreSQL skips the rest of the batch; the proxy must keep its
// place in the protocol and record nothing from the failed batch.
func TestBatchWithAnErrorInTheMiddle(t *testing.T) {
	tb := tableName("px_batch")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int"})
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s SELECT g, 0 FROM generate_series(1, 10) g", tb, tb))
			pool := h.pool(mode)
			ctx := context.Background()

			b := &pgx.Batch{}
			b.Queue(fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1", tb), 1)
			b.Queue("SELECT 1/0")
			b.Queue(fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1", tb), 2)
			err := pool.SendBatch(ctx, b).Close()
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "22012" {
				t.Fatalf("want division by zero, got %v", err)
			}
			if txns, _ := h.reported(); len(txns) != 0 {
				t.Fatalf("a failed batch is one rolled back transaction, got %d reported", len(txns))
			}

			// The same connections keep working, and a good batch is
			// recorded.
			b = &pgx.Batch{}
			for id := 1; id <= 10; id++ {
				b.Queue(fmt.Sprintf("SELECT n FROM %s WHERE id = $1", tb), id)
				b.Queue(fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1", tb), id)
			}
			br := pool.SendBatch(ctx, b)
			for id := 1; id <= 10; id++ {
				var n int
				if err := br.QueryRow().Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					t.Fatalf("row %d: n = %d, want 0", id, n)
				}
				if _, err := br.Exec(); err != nil {
					t.Fatal(err)
				}
			}
			if err := br.Close(); err != nil {
				t.Fatal(err)
			}
			txns, anomalies := h.reported()
			reads, writes := 0, 0
			for _, txn := range txns {
				reads += len(txn.Reads)
				writes += len(txn.Writes)
			}
			want := 10
			if mode == pgx.QueryExecModeSimpleProtocol {
				// pgx sends the batch as one string of many statements,
				// which the proxy forwards without tracking.
				want = 0
			}
			if reads != want || writes != want {
				t.Fatalf("recorded %d reads and %d writes, want %d and %d", reads, writes, want, want)
			}
			if len(anomalies) != 0 {
				t.Fatalf("false alarm: %v", kinds(anomalies))
			}
		})
	}
}

// TestStaleCountThroughProxy runs Gitea's comment path through the proxy
// in every query exec mode: two transactions add a comment and count the
// comments again; the second count waits for the first one's row lock and
// then stores a count that misses the first comment. The proxy takes the
// count's parameters from Bind (or the literals from the SQL in the simple
// protocol), so both counts name the same condition.
func TestStaleCountThroughProxy(t *testing.T) {
	issue, comment := tableName("px_issue"), tableName("px_comment")
	h := newHarness(t, map[string]string{
		issue:   "id int PRIMARY KEY, num_comments int NOT NULL DEFAULT 0",
		comment: "id serial PRIMARY KEY, issue_id int NOT NULL, body text",
	})
	add := fmt.Sprintf("INSERT INTO %s (issue_id, body) VALUES ($1, 'hi')", comment)
	recount := fmt.Sprintf("UPDATE %s SET num_comments = (SELECT count(*) FROM %s WHERE issue_id = $1) WHERE id = $1", issue, comment)
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; DELETE FROM %s; INSERT INTO %s VALUES (1, 0)", comment, issue, issue))
			pool := h.pool(mode)
			ctx := context.Background()
			c1, _ := pool.Acquire(ctx)
			defer c1.Release()
			c2, _ := pool.Acquire(ctx)
			defer c2.Release()
			t1, err := c1.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t2, err := c2.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, tx := range []pgx.Tx{t1, t2} {
				if _, err := tx.Exec(ctx, add, 1); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := t1.Exec(ctx, recount, 1); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := t2.Exec(ctx, recount, 1)
				done <- err
			}()
			for i := 0; ; i++ {
				var n int
				if err := h.direct.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND strpos(query, $1) > 0", issue).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n > 0 {
					break
				}
				if i > 200 {
					t.Fatal("the second count never waited")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := t1.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := t2.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var stored int
			if err := h.direct.QueryRow(ctx, fmt.Sprintf("SELECT num_comments FROM %s WHERE id = 1", issue)).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != 1 {
				t.Fatalf("the race did not happen: stored %d", stored)
			}
			txns, anomalies := h.reported()
			if len(txns) != 2 || len(txns[0].Preds) != 1 || len(txns[1].Preds) != 1 || txns[0].Preds[0].Pred != txns[1].Preds[0].Pred {
				t.Fatalf("both counts should name one condition: %+v", txns)
			}
			if len(anomalies) != 1 || anomalies[0].Kind != checker.GSingle || !anomalies[0].Phantom {
				t.Fatalf("want one stale count, got %+v", anomalies)
			}
		})
	}
}

// Two bookings checked with NOT EXISTS at the same time, through the proxy
// in every query exec mode: both insert, and each check missed the other's
// row. The app sees only the command tag.
func TestDoubleBookingThroughProxy(t *testing.T) {
	booking := tableName("px_booking")
	h := newHarness(t, map[string]string{booking: "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL"})
	q := fmt.Sprintf("INSERT INTO %s (id, room, day) SELECT $1, $2, $3 WHERE NOT EXISTS (SELECT 1 FROM %s WHERE room = $2 AND day = $3)", booking, booking)
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec("DELETE FROM " + booking)
			pool := h.pool(mode)
			ctx := context.Background()
			c1, _ := pool.Acquire(ctx)
			defer c1.Release()
			c2, _ := pool.Acquire(ctx)
			defer c2.Release()
			t1, err := c1.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t2, err := c2.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for i, tx := range []pgx.Tx{t1, t2} {
				tag, err := tx.Exec(ctx, q, i+1, 5, 7)
				if err != nil || tag.String() != "INSERT 0 1" {
					t.Fatalf("tag %q: %v", tag, err)
				}
			}
			for _, tx := range []pgx.Tx{t1, t2} {
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			_, anomalies := h.reported()
			if len(anomalies) != 1 || anomalies[0].Kind != checker.WriteSkew || !anomalies[0].Phantom {
				t.Fatalf("want one write skew through a condition, got %+v", anomalies)
			}
		})
	}
}

// MERGE through the proxy: the app gets the command tag and no rows (the
// hidden RETURNING rows are dropped), and the lost update is found.
func TestMergeThroughProxy(t *testing.T) {
	acct := tableName("px_acct")
	h := newHarness(t, map[string]string{acct: "id int PRIMARY KEY, balance int NOT NULL"})
	read := fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct)
	merge := fmt.Sprintf("MERGE INTO %s a USING (VALUES ($2::int, $1::int)) s (id, b) ON a.id = s.id "+
		"WHEN MATCHED THEN UPDATE SET balance = s.b WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.b)", acct)
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s VALUES (1, 100)", acct, acct))
			pool := h.pool(mode)
			ctx := context.Background()
			c1, _ := pool.Acquire(ctx)
			defer c1.Release()
			c2, _ := pool.Acquire(ctx)
			defer c2.Release()
			t1, err := c1.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t2, err := c2.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var bal [2]int
			for i, tx := range []pgx.Tx{t1, t2} {
				if err := tx.QueryRow(ctx, read, 1).Scan(&bal[i]); err != nil {
					t.Fatal(err)
				}
			}
			for i, tx := range []pgx.Tx{t1, t2} {
				tag, err := tx.Exec(ctx, merge, bal[i]+10*(i+1), 1)
				if err != nil || tag.String() != "MERGE 1" {
					t.Fatalf("tag %q: %v", tag, err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			txns, anomalies := h.reported()
			if len(txns) != 2 || len(txns[0].Writes) != 1 || len(txns[0].Reads) != 1 {
				t.Fatalf("each transaction should have one read and one write: %+v", txns)
			}
			if len(anomalies) != 1 || anomalies[0].Kind != checker.LostUpdate {
				t.Fatalf("want one lost update, got %+v", anomalies)
			}
		})
	}
}

// A lost update whose write is inside WITH, and a GROUP BY read, through
// the proxy in every pgx mode: the app gets its own columns only, and the
// rows written and read reach the checker.
func TestWithAndGroupByThroughProxy(t *testing.T) {
	acct := tableName("px_acct")
	h := newHarness(t, map[string]string{acct: "id int PRIMARY KEY, owner text NOT NULL, balance int NOT NULL"})
	read := fmt.Sprintf("SELECT owner, sum(balance) FROM %s WHERE id = $1 GROUP BY owner", acct)
	write := fmt.Sprintf("WITH u AS (UPDATE %s SET balance = $1 WHERE id = $2 RETURNING id, balance) SELECT id, balance FROM u", acct)
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec(fmt.Sprintf("DELETE FROM %s; INSERT INTO %s VALUES (1, 'ann', 100)", acct, acct))
			pool := h.pool(mode)
			ctx := context.Background()
			c1, _ := pool.Acquire(ctx)
			defer c1.Release()
			c2, _ := pool.Acquire(ctx)
			defer c2.Release()
			t1, err := c1.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t2, err := c2.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var sums [2]int
			for i, tx := range []pgx.Tx{t1, t2} {
				var owner string
				if err := tx.QueryRow(ctx, read, 1).Scan(&owner, &sums[i]); err != nil || owner != "ann" || sums[i] != 100 {
					t.Fatalf("read %q %d: %v", owner, sums[i], err)
				}
			}
			for i, tx := range []pgx.Tx{t1, t2} {
				var id, bal int
				if err := tx.QueryRow(ctx, write, sums[i]+10*(i+1), 1).Scan(&id, &bal); err != nil || id != 1 || bal != sums[i]+10*(i+1) {
					t.Fatalf("write got %d %d: %v", id, bal, err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			txns, anomalies := h.reported()
			if len(txns) != 2 || len(txns[0].Writes) != 1 || len(txns[0].Reads) != 1 {
				t.Fatalf("each transaction should have one read and one write: %+v", txns)
			}
			if len(anomalies) != 1 || anomalies[0].Kind != checker.LostUpdate {
				t.Fatalf("want one lost update, got %+v", anomalies)
			}
		})
	}
}

// A check, then an insert, through the proxy in every query exec mode: two
// at once both book the room, and each check missed the other's row. One
// after the other, the second finds the first and books nothing. The app
// gets its RETURNING id and command tags as without IsoWatch, also after
// DISCARD ALL (the hidden statement is parsed again every time), and a
// second INSERT in a transaction reuses it.
func TestCheckThenInsertThroughProxy(t *testing.T) {
	booking := tableName("px_book2")
	h := newHarness(t, map[string]string{booking: "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL"})
	checks := []string{
		fmt.Sprintf("SELECT id FROM %s WHERE room = $1 AND day = $2", booking),
		fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s WHERE room = $1 AND day = $2)", booking),
	}
	insert := fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, $3) RETURNING id", booking)
	for _, mode := range modes {
		for ci, check := range checks {
			t.Run(fmt.Sprintf("%s/%d", mode, ci), func(t *testing.T) {
				h.reset()
				h.exec("DELETE FROM " + booking)
				pool := h.pool(mode)
				ctx := context.Background()
				look := func(tx pgx.Tx) bool {
					rows, err := tx.Query(ctx, check, 5, 7)
					if err != nil {
						t.Fatal(err)
					}
					found := false
					for rows.Next() {
						vals, err := rows.Values()
						if err != nil {
							t.Fatal(err)
						}
						if len(vals) != 1 {
							t.Fatalf("%d columns", len(vals))
						}
						if b, ok := vals[0].(bool); !ok || b {
							found = true
						}
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					return found
				}
				book := func(tx pgx.Tx, id int) {
					var got int
					if err := tx.QueryRow(ctx, insert, id, 5, 7).Scan(&got); err != nil || got != id {
						t.Fatalf("insert: id %d, %v", got, err)
					}
				}
				c1, _ := pool.Acquire(ctx)
				defer c1.Release()
				c2, _ := pool.Acquire(ctx)
				defer c2.Release()

				// One after the other.
				t1, err := c1.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if look(t1) {
					t.Fatal("found a booking")
				}
				book(t1, 1)
				if err := t1.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				t2, err := c2.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if !look(t2) {
					t.Fatal("the second check did not find the first booking")
				}
				if err := t2.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if _, anomalies := h.reported(); len(anomalies) != 0 {
					t.Fatalf("one after the other: %+v", anomalies)
				}

				// At once, after DISCARD ALL on one connection. (pgx's own
				// statement cache does not survive DISCARD ALL, with or
				// without the proxy, so not in that mode.)
				h.exec("DELETE FROM " + booking)
				if mode != pgx.QueryExecModeCacheStatement {
					if _, err := c1.Exec(ctx, "DISCARD ALL"); err != nil {
						t.Fatal(err)
					}
				}
				t1, err = c1.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t2, err = c2.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if look(t1) || look(t2) {
					t.Fatal("found a booking")
				}
				book(t1, 1)
				book(t2, 2)
				book(t1, 3) // the hidden statement again
				for _, tx := range []pgx.Tx{t1, t2} {
					if err := tx.Commit(ctx); err != nil {
						t.Fatal(err)
					}
				}
				_, anomalies := h.reported()
				if len(anomalies) != 1 || anomalies[0].Kind != checker.WriteSkew || !anomalies[0].Phantom {
					t.Fatalf("want one write skew through a condition, got %+v", anomalies)
				}
			})
		}
	}
}

// A read in one transaction is never the check of an INSERT in the next,
// also when both run outside BEGIN on the same connection: the INSERT
// still carries the condition (the client side cannot tell where the
// first transaction ended), but nothing is recorded from it.
func TestCheckFromAnotherTransactionIsNotUsed(t *testing.T) {
	booking := tableName("px_book3")
	h := newHarness(t, map[string]string{booking: "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL"})
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			h.reset()
			h.exec("DELETE FROM " + booking)
			ctx := context.Background()
			c, err := h.pool(mode).Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Release()
			if _, err := c.Exec(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE room = $1 AND day = $2", booking), 5, 7); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, $3)", booking), 1, 5, 7); err != nil {
				t.Fatal(err)
			}
			txns, _ := h.reported()
			inserts := 0
			for _, x := range txns {
				if len(x.Writes) > 0 {
					inserts++
					if len(x.Preds) != 0 {
						t.Fatalf("the insert recorded a condition from another transaction: %+v", x.Preds)
					}
				}
			}
			if inserts != 1 {
				t.Fatalf("%d inserting transactions reported, want 1", inserts)
			}
		})
	}
}
