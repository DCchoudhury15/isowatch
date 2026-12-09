package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DCchoudhury15/isowatch/capture"
	"github.com/DCchoudhury15/isowatch/history"
)

// The same transaction (read one row, update it) straight to PostgreSQL
// and through the proxy, with the table watched or not. Needs
// ISOWATCH_TEST_DSN:
//
//	ISOWATCH_TEST_DSN=postgres://postgres:postgres@localhost:55432/postgres \
//	    go test -run '^$' -bench . ./proxy/
func BenchmarkReadUpdate(b *testing.B) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		b.Skip("ISOWATCH_TEST_DSN not set")
	}
	ctx := context.Background()
	direct, err := pgxpool.New(ctx, dsn)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(direct.Close)
	tbl := tableName("iw_pxbench")
	if _, err := direct.Exec(ctx, fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY, n int); INSERT INTO %[1]s SELECT g, 0 FROM generate_series(1, 1000) g", tbl)); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _, _ = direct.Exec(context.Background(), "DROP TABLE IF EXISTS "+tbl) })
	other := tableName("iw_pxbench_other")
	if _, err := direct.Exec(ctx, fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY)", other)); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _, _ = direct.Exec(context.Background(), "DROP TABLE IF EXISTS "+other) })

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		b.Fatal(err)
	}
	upstream := net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
	startProxy := func(watch []string) uint16 {
		mon, err := capture.New(ctx, direct, capture.Config{
			Tables: watch,
			Sink:   capture.SinkFunc(func(context.Context, *history.Txn) {}),
		})
		if err != nil {
			b.Fatal(err)
		}
		px, err := New(Config{
			Upstream: upstream,
			Monitor:  mon,
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			b.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			b.Fatal(err)
		}
		go func() { _ = px.Serve(ln) }()
		b.Cleanup(func() { px.Close() })
		return uint16(ln.Addr().(*net.TCPAddr).Port)
	}
	unwatched := startProxy([]string{other})
	watched := startProxy([]string{tbl})

	connect := func(port uint16, mode pgx.QueryExecMode) *pgxpool.Pool {
		pc, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			b.Fatal(err)
		}
		if port != 0 {
			pc.ConnConfig.Host = "127.0.0.1"
			pc.ConnConfig.Port = port
			pc.ConnConfig.Fallbacks = nil
			pc.ConnConfig.TLSConfig = nil
		}
		pc.ConnConfig.DefaultQueryExecMode = mode
		pc.MaxConns = 24
		p, err := pgxpool.NewWithConfig(ctx, pc)
		if err != nil {
			b.Fatal(err)
		}
		return p
	}

	sel := fmt.Sprintf("SELECT n FROM %s WHERE id = $1", tbl)
	upd := fmt.Sprintf("UPDATE %s SET n = $1 WHERE id = $2", tbl)
	txn := func(b *testing.B, pool *pgxpool.Pool, id int) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		var n int
		if err := tx.QueryRow(ctx, sel, id).Scan(&n); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(ctx, upd, n+1, id); err != nil {
			b.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}

	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		for _, path := range []struct {
			name string
			port uint16
		}{{"direct", 0}, {"proxy", unwatched}, {"proxy-watched", watched}} {
			pool := connect(path.port, mode)
			b.Run(fmt.Sprintf("%s/%s", mode, path.name), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					txn(b, pool, 1+i%1000)
				}
			})
			b.Run(fmt.Sprintf("%s/%s/parallel", mode, path.name), func(b *testing.B) {
				b.SetParallelism(2) // 2 x GOMAXPROCS clients
				var next atomic.Int64
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						// Different rows, so the clients rarely wait on
						// each other's row locks.
						txn(b, pool, 1+int(next.Add(1)%1000))
					}
				})
			})
			pool.Close()
		}
	}
}
