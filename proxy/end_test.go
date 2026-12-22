package proxy

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DCchoudhury15/isowatch/capture"
	"github.com/DCchoudhury15/isowatch/history"
)

// These tests are about how connections end, and what one bad connection
// does to the others.

// TestKilledClient: an app that is killed does not say goodbye. PostgreSQL
// must still end its session, roll its transaction back and release its
// locks, as it does without the proxy.
func TestKilledClient(t *testing.T) {
	pki := newPKI(t, "127.0.0.1")
	ends := []struct {
		name string
		end  func(net.Conn) error
	}{
		{"closed", net.Conn.Close},
		{"reset", func(c net.Conn) error { _ = c.(*net.TCPConn).SetLinger(0); return c.Close() }},
		{"in the middle of a message", func(c net.Conn) error { _, _ = c.Write([]byte{'Q', 0, 0}); return c.Close() }},
	}
	for _, upstreamTLS := range []bool{false, true} {
		if upstreamTLS && pgBouncerPlace != "" {
			continue // PgBouncer runs without TLS here
		}
		tb := tableName("px_killed")
		h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, v int"}, func(c *Config) {
			if upstreamTLS {
				c.Upstream = startTLSFront(t, c.Upstream, &pki.cert).addr
				c.UpstreamTLS = &tls.Config{RootCAs: pki.pool, ServerName: "127.0.0.1"}
			}
		})
		h.exec(fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", tb))
		for _, tc := range ends {
			t.Run(fmt.Sprintf("%s, upstream TLS %v", tc.name, upstreamTLS), func(t *testing.T) {
				h.reset()
				app := hijack(t, "127.0.0.1", h.port)
				exchange(t, app, &pgproto3.Query{String: "BEGIN"})
				exchange(t, app, &pgproto3.Query{String: fmt.Sprintf("UPDATE %s SET v = 100 WHERE id = 1", tb)})
				if err := tc.end(app.Conn); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				// Waits for the lock of the killed app's transaction.
				var v int
				if err := h.direct.QueryRow(ctx, fmt.Sprintf("UPDATE %s SET v = v + 1 WHERE id = 1 RETURNING v", tb)).Scan(&v); err != nil {
					t.Fatalf("the killed app's transaction still holds its lock: %v", err)
				}
				if v >= 100 {
					t.Fatalf("v = %d: the killed app's transaction was committed", v)
				}
				for n := 1; n != 0; time.Sleep(5 * time.Millisecond) {
					if err := h.direct.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE pid = $1", app.PID).Scan(&n); err != nil {
						t.Fatalf("the killed app's session is still there: %v", err)
					}
				}
				if txns, _ := h.reported(); len(txns) != 0 {
					t.Fatalf("a transaction that was rolled back is reported: %+v", txns)
				}
			})
		}
	}
}

// TestHalfClosedClient: a client may close its side right after its last
// message and still read the answers. It gets the same bytes as directly.
func TestHalfClosedClient(t *testing.T) {
	tb := tableName("px_half")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, v int"})
	h.exec(fmt.Sprintf("INSERT INTO %s SELECT i, i FROM generate_series(1, 5000) i", tb))
	answers := func(host string, port uint16) string {
		hc := hijack(t, host, port)
		_ = hc.Conn.SetDeadline(time.Now().Add(10 * time.Second))
		var out []byte
		for range 3 {
			var err error
			if out, err = (&pgproto3.Query{String: fmt.Sprintf("SELECT id, v FROM %s WHERE v > 0", tb)}).Encode(out); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := hc.Conn.Write(out); err != nil {
			t.Fatal(err)
		}
		if err := hc.Conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		in, err := io.ReadAll(hc.Conn)
		if err != nil {
			t.Fatalf("after %d bytes: %v", len(in), err)
		}
		return string(in)
	}
	want, got := answers("", 0), answers("127.0.0.1", h.port)
	if len(want) < 100_000 || got != want {
		t.Fatalf("%d bytes through the proxy, %d directly, the same: %v", len(got), len(want), got == want)
	}
	if txns, _ := h.reported(); len(txns) != 3 {
		t.Fatalf("%d transactions reported, want 3", len(txns))
	}
}

// panicHandler is a log handler with a bug.
type panicHandler struct{ slog.Handler }

func (panicHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (panicHandler) Handle(context.Context, slog.Record) error { panic("bug in the logger") }

// TestPanicEndsOnlyItsConnection: a bug that one connection runs into must
// not end the connections of every other app. The panics here come from a
// sink (while a reply is handled) and a logger (while a request is).
func TestPanicEndsOnlyItsConnection(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tb := tableName("px_panic")
	log := &lockedBuffer{}
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, v int"}, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(log, nil))
		c.Monitor, err = capture.New(ctx, pool, capture.Config{
			Tables: []string{tb},
			Logger: slog.New(panicHandler{}),
			Sink: capture.SinkFunc(func(_ context.Context, x *history.Txn) {
				if x.Name == "bad" {
					panic("bug in the sink")
				}
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	h.exec(fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", tb))
	update := fmt.Sprintf("UPDATE %s SET v = v + 1 WHERE id = 1", tb)
	connect := func() *pgx.Conn {
		c, err := pgx.Connect(ctx, h.url("sslmode=disable"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(ctx) })
		return c
	}
	other := connect()
	for i, bad := range []struct{ setup, sql, panics string }{
		{"SELECT 1", update + " /*isowatch_name='bad'*/", "bug in the sink"},
		{"SET search_path = nosuchschema, public", update, "bug in the logger"},
	} {
		h.desyncs++
		c := connect()
		if _, err := c.Exec(ctx, bad.setup); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := c.Exec(cctx, bad.sql)
		if err == nil || cctx.Err() != nil {
			t.Fatalf("%s: the connection should be closed at once: %v", bad.panics, err)
		}
		cancel()
		for _, good := range []*pgx.Conn{other, connect()} {
			if _, err := good.Exec(ctx, update); err != nil {
				t.Fatalf("%s: another connection: %v", bad.panics, err)
			}
		}
		if l := log.String(); !strings.Contains(l, bad.panics) || strings.Count(l, "stack=") != i+1 {
			t.Fatalf("the panic and its stack should be in the log: %s", l)
		}
	}
}

// fullListener has no file descriptors left for the first connections.
type fullListener struct {
	net.Listener
	fails atomic.Int32
}

func (l *fullListener) Accept() (net.Conn, error) {
	if l.fails.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

// TestAcceptErrorsPass: when the process has too many open files, the proxy
// waits for some to close. It does not stop, which would end the
// connections that work.
func TestAcceptErrorsPass(t *testing.T) {
	h := newHarness(t, map[string]string{tableName("px_accept"): "id int PRIMARY KEY"}, func(c *Config) { c.Logger = slog.New(slog.DiscardHandler) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	full := &fullListener{Listener: ln}
	full.fails.Store(3)
	served := make(chan error, 1)
	go func() { served <- h.px.Serve(full) }()
	h.port = uint16(ln.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, h.url("sslmode=disable"))
	if err != nil {
		select {
		case serr := <-served:
			t.Fatalf("the proxy stopped: %v", serr)
		default:
			t.Fatal(err)
		}
	}
	_ = c.Close(ctx)
	// An error that will not pass still ends Serve.
	ln.Close()
	select {
	case err := <-served:
		if err == nil {
			t.Fatal("Serve should return the error of a closed listener")
		}
	case <-ctx.Done():
		t.Fatal("Serve goes on with a closed listener")
	}
}

// TestSilentClient: a client that never sends its startup packet, with or
// without TLS, does not hold a connection forever. One that did may stay
// silent for as long as it likes.
func TestSilentClient(t *testing.T) {
	defer func(d time.Duration) { startupTimeout = d }(startupTimeout)
	startupTimeout = 200 * time.Millisecond
	pki := newPKI(t, "127.0.0.1")
	h := newHarness(t, map[string]string{tableName("px_silent"): "id int PRIMARY KEY"}, func(c *Config) { c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{pki.cert}} })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	good, err := pgx.Connect(ctx, h.url("sslmode=require"))
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close(ctx)

	addr := fmt.Sprintf("127.0.0.1:%d", h.port)
	ended := func(what string, c net.Conn) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, err := c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
			t.Fatalf("%s: read %d bytes, %v, want the connection closed", what, n, err)
		}
	}
	plain, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	ended("no bytes", plain)

	asked, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer asked.Close()
	req := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 8), codeSSLRequest)
	if _, err := asked.Write(req); err != nil {
		t.Fatal(err)
	}
	var yes [1]byte
	if _, err := io.ReadFull(asked, yes[:]); err != nil || yes[0] != 'S' {
		t.Fatalf("answer to SSLRequest: %q %v", yes, err)
	}
	tc := tls.Client(asked, &tls.Config{RootCAs: pki.pool, ServerName: "127.0.0.1"})
	if err := tc.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	ended("nothing after the TLS handshake", tc)

	time.Sleep(2 * startupTimeout)
	if err := good.Ping(ctx); err != nil {
		t.Fatalf("a connection that is only idle was closed: %v", err)
	}
}
