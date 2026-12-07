package main

import (
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// A -http address that is already taken stops the proxy at start. It used
// to log an error and keep running without /stats, so a script polling
// /stats could read an older proxy that still held the port.
func TestRunFailsWhenHTTPAddressIsTaken(t *testing.T) {
	dsn := os.Getenv("ISOWATCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ISOWATCH_TEST_DSN not set")
	}
	u := strings.SplitN(strings.SplitN(dsn, "@", 2)[1], "/", 2)[0] // host:port
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	o := options{listen: "127.0.0.1:0", upstream: u, dsn: dsn, watchAll: true, sink: "log",
		groupBy: "transaction", keys: "hash", httpAddr: taken.Addr().String()}
	errc := make(chan error, 1)
	go func() { errc <- run(o, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "-http") {
			t.Fatalf("want an error about -http, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the proxy kept running with its -http address taken")
	}
}
