package proxy

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// PgBouncer next to the proxy, as docs/proxy.md says it can stand. These
// tests need the pgbouncer program too:
//
//	ISOWATCH_TEST_PGBOUNCER=/usr/sbin/pgbouncer

// pgBouncerPlace makes newHarness put PgBouncer into the path. The tests of
// this package run one at a time, so a variable is enough.
var pgBouncerPlace string

const (
	pgBouncerUpstream = "app, proxy, PgBouncer, PostgreSQL"
	pgBouncerInFront  = "app, PgBouncer, proxy, PostgreSQL"
)

// TestPgBouncer runs the tests that count anomalies and compare results
// again with PgBouncer in transaction mode on either side of the proxy.
// There, transactions of different clients share server connections, and
// PgBouncer renames and answers for prepared statements, the proxy's own
// __isowatch_check included.
func TestPgBouncer(t *testing.T) {
	if os.Getenv("ISOWATCH_TEST_PGBOUNCER") == "" {
		t.Skip("ISOWATCH_TEST_PGBOUNCER not set")
	}
	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{"LostUpdateCountedExactly", TestLostUpdateCountedExactly},
		{"AtomicUpdateIsQuiet", TestAtomicUpdateIsQuiet},
		{"WriteSkewAcrossTables", TestWriteSkewAcrossTables},
		{"FailedTransactionsAreNotReported", TestFailedTransactionsAreNotReported},
		{"TraceAndNameFromComments", TestTraceAndNameFromComments},
		{"BatchWithAnErrorInTheMiddle", TestBatchWithAnErrorInTheMiddle},
		{"StaleCount", TestStaleCountThroughProxy},
		{"DoubleBooking", TestDoubleBookingThroughProxy},
		{"CheckThenInsert", TestCheckThenInsertThroughProxy},
		{"SearchPathPerTransaction", TestSearchPathPerTransaction},
		{"ResultsAreIdentical", TestResultsAreIdentical},
		{"CancelRequest", TestCancelRequest},
		{"KilledClient", TestKilledClient},
	}
	defer func() { pgBouncerPlace = "" }()
	for _, place := range []string{pgBouncerUpstream, pgBouncerInFront} {
		t.Run(place, func(t *testing.T) {
			pgBouncerPlace = place
			for _, test := range tests {
				t.Run(test.name, test.run)
			}
		})
	}
}

// startPgBouncer runs PgBouncer in transaction mode in front of upstream
// and returns the port it listens on. It logs in with the user of the test
// DSN. 8 server connections are fewer than the clients of the tests, so
// clients have to share them.
func startPgBouncer(t *testing.T, upstream string) (port uint16) {
	t.Helper()
	cfg, err := pgx.ParseConfig(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port = uint16(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	upHost, upPort, err := net.SplitHostPort(upstream)
	if err != nil {
		t.Fatal(err)
	}
	if upHost == "localhost" {
		upHost = "127.0.0.1"
	}
	dir := t.TempDir()
	users := filepath.Join(dir, "users.txt")
	ini := filepath.Join(dir, "pgbouncer.ini")
	if err := os.WriteFile(users, []byte(fmt.Sprintf("%q %q\n", cfg.User, cfg.Password)), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "pgbouncer.log")
	conf := fmt.Sprintf(`[databases]
* = host=%s port=%s
[pgbouncer]
listen_addr = 127.0.0.1
listen_port = %d
unix_socket_dir =
auth_type = scram-sha-256
auth_file = %s
pool_mode = transaction
default_pool_size = 8
max_client_conn = 200
max_prepared_statements = 200
logfile = %s
`, upHost, upPort, port, users, log)
	if err := os.WriteFile(ini, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Getenv("ISOWATCH_TEST_PGBOUNCER"), ini)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start PgBouncer: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGQUIT) // stop now, do not wait for clients
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("PgBouncer did not stop")
			_ = cmd.Process.Kill()
		}
		b, _ := os.ReadFile(log)
		if !strings.Contains(string(b), "login attempt") {
			t.Error("no client connected to PgBouncer")
		}
		if t.Failed() {
			t.Logf("PgBouncer's log:\n%s", b)
		}
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			return port
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(log)
			t.Fatalf("PgBouncer does not answer on %s: %v\n%s", addr, err, b)
		}
	}
}
