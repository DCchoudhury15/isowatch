package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// testPKI is a certificate authority and one server certificate it signed.
type testPKI struct {
	pool            *x509.CertPool
	caPEM           []byte
	cert            tls.Certificate
	certPEM, keyPEM []byte
}

// newPKI makes a CA and a certificate for hosts (IP addresses or names).
func newPKI(t *testing.T, hosts ...string) testPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "isowatch test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hosts[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			leaf.IPAddresses = append(leaf.IPAddresses, ip)
		} else {
			leaf.DNSNames = append(leaf.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	p := testPKI{
		pool:    x509.NewCertPool(),
		caPEM:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
	p.pool.AddCert(caCert)
	if p.cert, err = tls.X509KeyPair(p.certPEM, p.keyPEM); err != nil {
		t.Fatal(err)
	}
	return p
}

// caFile writes the CA certificate to a file, for sslrootcert.
func (p testPKI) caFile(t *testing.T) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(name, p.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

// url is a connection string to the proxy with extra settings.
func (h *harness) url(extra string) string {
	base, _ := pgx.ParseConfig(testDSN(h.t))
	return fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?%s", base.User, base.Password, h.port, base.Database, extra)
}

// readAndUpdate runs one tracked read-then-write transaction on conn and
// checks the proxy reported it with its read and its write.
func readAndUpdate(t *testing.T, h *harness, conn *pgx.Conn, table string) {
	t.Helper()
	ctx := context.Background()
	h.reset()
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT n FROM %s WHERE id = $1", table), 1).Scan(&n); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET n = $1 WHERE id = $2", table), n+1, 1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	txns, _ := h.reported()
	if len(txns) != 1 || len(txns[0].Reads) != 1 || len(txns[0].Writes) != 1 {
		t.Fatalf("want one transaction with one read and one write, got %+v", txns)
	}
}

func isTLS(conn *pgx.Conn) bool {
	_, ok := conn.PgConn().Conn().(*tls.Conn)
	return ok
}

// TestClientTLS: clients connect with TLS, after an SSLRequest or with
// direct TLS, the certificate checks out, and transactions are tracked as
// without TLS.
func TestClientTLS(t *testing.T) {
	tb := tableName("px_tls")
	pki := newPKI(t, "127.0.0.1")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int"}, func(c *Config) {
		c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{pki.cert}}
	})
	h.exec(fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", tb))
	ca := pki.caFile(t)
	ctx := context.Background()
	for _, extra := range []string{
		"sslmode=verify-full&sslrootcert=" + ca,
		"sslmode=verify-full&sslnegotiation=direct&sslrootcert=" + ca,
	} {
		t.Run(extra, func(t *testing.T) {
			conn, err := pgx.Connect(ctx, h.url(extra))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			if !isTLS(conn) {
				t.Fatal("the connection is not encrypted")
			}
			readAndUpdate(t, h, conn, tb)
		})
	}
	// Plain connections still work when TLS is not required.
	conn, err := pgx.Connect(ctx, h.url("sslmode=disable"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if isTLS(conn) {
		t.Fatal("sslmode=disable gave a TLS connection")
	}
	readAndUpdate(t, h, conn, tb)
	// A certificate for another host fails verify-full.
	other := newPKI(t, "db.example.com")
	h2 := newHarness(t, map[string]string{tableName("px_tls2"): "id int PRIMARY KEY"}, func(c *Config) {
		c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{other.cert}}
	})
	if _, err := pgx.Connect(ctx, h2.url("sslmode=verify-full&sslrootcert="+other.caFile(t))); err == nil {
		t.Fatal("verify-full must fail with a certificate for another host")
	}
}

// TestRequireTLS: a client that starts without TLS gets 28000, as from a
// hostssl-only PostgreSQL; with TLS it works.
func TestRequireTLS(t *testing.T) {
	tb := tableName("px_reqtls")
	pki := newPKI(t, "127.0.0.1")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int"}, func(c *Config) {
		c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{pki.cert}}
		c.RequireTLS = true
	})
	h.exec(fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", tb))
	ctx := context.Background()
	_, err := pgx.Connect(ctx, h.url("sslmode=disable"))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28000" {
		t.Fatalf("want 28000 for a client without TLS, got %v", err)
	}
	conn, err := pgx.Connect(ctx, h.url("sslmode=require"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if !isTLS(conn) {
		t.Fatal("the connection is not encrypted")
	}
	readAndUpdate(t, h, conn, tb)
}

var sslRequest = []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}

// TestDataAfterSSLRequestIsRefused: bytes sent after the SSLRequest but
// before the handshake would be read as if they came over TLS
// (CVE-2021-23214), so the proxy closes the connection without "S".
func TestDataAfterSSLRequestIsRefused(t *testing.T) {
	pki := newPKI(t, "127.0.0.1")
	h := newHarness(t, map[string]string{tableName("px_inject"): "id int PRIMARY KEY"}, func(c *Config) {
		c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{pki.cert}}
	})
	addr := fmt.Sprintf("127.0.0.1:%d", h.port)
	first := func(payload []byte) (byte, error) {
		nc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		if _, err := nc.Write(payload); err != nil {
			t.Fatal(err)
		}
		_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
		var b [1]byte
		_, err = io.ReadFull(nc, b[:])
		return b[0], err
	}
	if b, err := first(sslRequest); err != nil || b != 'S' {
		t.Fatalf("an SSLRequest alone should get S, got %q %v", b, err)
	}
	startup := []byte{0, 0, 0, 8, 0, 3, 0, 0}
	b, err := first(append(append([]byte{}, sslRequest...), startup...))
	if err == nil {
		t.Fatalf("got %q: the proxy must close the connection", b)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("the proxy kept the connection open")
	}
}

// TestDirectTLSNeedsALPN: direct TLS without the ALPN protocol
// "postgresql" is closed after the handshake, as PostgreSQL does.
func TestDirectTLSNeedsALPN(t *testing.T) {
	pki := newPKI(t, "127.0.0.1")
	h := newHarness(t, map[string]string{tableName("px_alpn"): "id int PRIMARY KEY"}, func(c *Config) {
		c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{pki.cert}}
	})
	addr := fmt.Sprintf("127.0.0.1:%d", h.port)
	read := func(protos []string) error {
		tc, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pki.pool, ServerName: "127.0.0.1", NextProtos: protos})
		if err != nil {
			return err
		}
		defer tc.Close()
		_ = tc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		var b [1]byte
		_, err = tc.Read(b[:])
		return err
	}
	var ne net.Error
	if err := read([]string{"postgresql"}); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("with ALPN the proxy should wait for the startup packet, got %v", err)
	}
	if err := read(nil); err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("without ALPN the proxy must close the connection, got %v", err)
	}
}

// tlsFront stands in for a PostgreSQL server with TLS on: it answers an
// SSLRequest with "S" and does the handshake (or answers "N" when cert is
// nil), then relays to the test database without TLS.
type tlsFront struct {
	addr                 string
	handshakes, refusals atomic.Int32
}

func startTLSFront(t *testing.T, upstream string, cert *tls.Certificate) *tlsFront {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &tlsFront{addr: ln.Addr().String()}
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(nc, upstream, cert)
		}
	}()
	return f
}

func (f *tlsFront) serve(nc net.Conn, upstream string, cert *tls.Certificate) {
	defer nc.Close()
	var hdr [8]byte
	if _, err := io.ReadFull(nc, hdr[:]); err != nil {
		return
	}
	var client net.Conn = nc
	var first []byte
	if binary.BigEndian.Uint32(hdr[4:8]) == codeSSLRequest {
		if cert == nil {
			f.refusals.Add(1)
			if _, err := nc.Write([]byte{'N'}); err != nil {
				return
			}
		} else {
			if _, err := nc.Write([]byte{'S'}); err != nil {
				return
			}
			tc := tls.Server(nc, &tls.Config{Certificates: []tls.Certificate{*cert}})
			if err := tc.Handshake(); err != nil {
				return
			}
			f.handshakes.Add(1)
			client = tc
		}
	} else {
		first = hdr[:]
	}
	db, err := net.Dial("tcp", upstream)
	if err != nil {
		return
	}
	defer db.Close()
	if _, err := db.Write(first); err != nil {
		return
	}
	go func() { _, _ = io.Copy(db, client); db.Close() }()
	_, _ = io.Copy(client, db)
}

// TestUpstreamTLS: the proxy uses TLS to PostgreSQL and checks its
// certificate; a database that does not offer TLS is refused unless the
// fallback is on; cancel requests go the same way.
func TestUpstreamTLS(t *testing.T) {
	tb := tableName("px_uptls")
	dbCfg, err := pgx.ParseConfig(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	db := net.JoinHostPort(dbCfg.Host, fmt.Sprint(dbCfg.Port))
	pki := newPKI(t, "127.0.0.1")
	ctx := context.Background()

	front := startTLSFront(t, db, &pki.cert)
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int"}, func(c *Config) {
		c.Upstream = front.addr
		c.UpstreamTLS = &tls.Config{RootCAs: pki.pool}
	})
	h.exec(fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", tb))
	conn, err := pgx.Connect(ctx, h.url("sslmode=disable"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	readAndUpdate(t, h, conn, tb)
	if front.handshakes.Load() == 0 {
		t.Fatal("the proxy did not use TLS to the database")
	}

	t.Run("cancel", func(t *testing.T) {
		before := front.handshakes.Load()
		marker := tableName("cancel_marker")
		cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if _, err := conn.Exec(cctx, "SELECT pg_sleep(10) /* "+marker+" */"); err == nil {
			t.Fatal("the query should have been canceled")
		}
		time.Sleep(500 * time.Millisecond)
		var running int
		err := h.direct.QueryRow(ctx,
			"SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%' || $1 || '%' AND pid <> pg_backend_pid()",
			marker).Scan(&running)
		if err != nil {
			t.Fatal(err)
		}
		if running != 0 {
			t.Fatal("the cancel request did not reach the database")
		}
		if front.handshakes.Load() == before {
			t.Fatal("the cancel request was not sent over TLS")
		}
	})

	t.Run("wrong CA", func(t *testing.T) {
		other := newPKI(t, "127.0.0.1")
		h := newHarness(t, map[string]string{tableName("px_uptls_ca"): "id int PRIMARY KEY"}, func(c *Config) {
			c.Upstream = front.addr
			c.UpstreamTLS = &tls.Config{RootCAs: other.pool}
		})
		if _, err := pgx.Connect(ctx, h.url("sslmode=disable")); err == nil {
			t.Fatal("a database certificate from another CA must be refused")
		}
	})

	t.Run("no TLS at the database", func(t *testing.T) {
		plain := startTLSFront(t, db, nil)
		h := newHarness(t, map[string]string{tableName("px_uptls_n"): "id int PRIMARY KEY"}, func(c *Config) {
			c.Upstream = plain.addr
			c.UpstreamTLS = &tls.Config{RootCAs: pki.pool}
		})
		_, err := pgx.Connect(ctx, h.url("sslmode=disable"))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "08006" {
			t.Fatalf("want 08006 when the database does not offer TLS, got %v", err)
		}
		h2 := newHarness(t, map[string]string{tableName("px_uptls_f"): "id int PRIMARY KEY"}, func(c *Config) {
			c.Upstream = plain.addr
			c.UpstreamTLS = &tls.Config{RootCAs: pki.pool}
			c.UpstreamTLSFallback = true
		})
		conn, err := pgx.Connect(ctx, h2.url("sslmode=disable"))
		if err != nil {
			t.Fatalf("with the fallback the connection should work: %v", err)
		}
		conn.Close(ctx)
		if plain.refusals.Load() < 2 {
			t.Fatal("the proxy did not ask the database for TLS")
		}
	})
}

// TestTLSConfigIsChecked: settings that cannot work are refused at New.
func TestTLSConfigIsChecked(t *testing.T) {
	mon := newHarness(t, map[string]string{tableName("px_tlscfg"): "id int PRIMARY KEY"}).mon
	if _, err := New(Config{Upstream: "db:5432", Monitor: mon, RequireTLS: true}); err == nil {
		t.Fatal("RequireTLS without ClientTLS must be refused")
	}
	if _, err := New(Config{Upstream: "db:5432", Monitor: mon, ClientTLS: &tls.Config{}}); err == nil {
		t.Fatal("ClientTLS without a certificate must be refused")
	}
	pki := newPKI(t, "db")
	p, err := New(Config{Upstream: "db:5432", Monitor: mon,
		ClientTLS:   &tls.Config{Certificates: []tls.Certificate{pki.cert}},
		UpstreamTLS: &tls.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	if p.serverTLS.NextProtos[0] != "postgresql" || p.serverTLS.MinVersion != tls.VersionTLS12 {
		t.Fatalf("client side: ALPN %v, min version %x", p.serverTLS.NextProtos, p.serverTLS.MinVersion)
	}
	if p.upstreamTLS.ServerName != "db" {
		t.Fatalf("upstream ServerName %q, want db", p.upstreamTLS.ServerName)
	}
}

// TestKeyPairReloads: a renewed certificate is picked up at the next
// handshake; a half-written renewal keeps the last good one.
func TestKeyPairReloads(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	write := func(cert, key []byte, at time.Time) {
		t.Helper()
		for name, b := range map[string][]byte{certFile: cert, keyFile: key} {
			if err := os.WriteFile(name, b, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(name, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	a, b := newPKI(t, "a.example"), newPKI(t, "b.example")
	now := time.Now()
	write(a.certPEM, a.keyPEM, now)
	k, err := LoadKeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func() string {
		c, err := k.GetCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		x, _ := x509.ParseCertificate(c.Certificate[0])
		return x.Subject.CommonName
	}
	if got := leaf(); got != "a.example" {
		t.Fatalf("got %s, want a.example", got)
	}
	write(b.certPEM, b.keyPEM, now.Add(time.Hour))
	if got := leaf(); got != "b.example" {
		t.Fatalf("after renewal got %s, want b.example", got)
	}
	write(a.certPEM, b.keyPEM, now.Add(2*time.Hour)) // certificate and key do not match
	if got := leaf(); got != "b.example" {
		t.Fatalf("a broken renewal must keep the last good certificate, got %s", got)
	}
	if k.Err() == nil {
		t.Fatal("Err should report the failed reload")
	}
	if _, err := LoadKeyPair(filepath.Join(dir, "missing.crt"), keyFile); err == nil {
		t.Fatal("a missing file must fail")
	}
}

// TestSecondSSLRequestIsRefused: an SSLRequest inside TLS is a protocol
// error; the proxy closes the connection instead of answering it in the
// clear.
func TestSecondSSLRequestIsRefused(t *testing.T) {
	pki := newPKI(t, "127.0.0.1")
	h := newHarness(t, map[string]string{tableName("px_twice"): "id int PRIMARY KEY"}, func(c *Config) {
		c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{pki.cert}}
	})
	tc, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", h.port),
		&tls.Config{RootCAs: pki.pool, ServerName: "127.0.0.1", NextProtos: []string{"postgresql"}})
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	if _, err := tc.Write(sslRequest); err != nil {
		t.Fatal(err)
	}
	_ = tc.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	_, err = tc.Read(b[:])
	var ne net.Error
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("the proxy must close the connection, got %q %v", b[0], err)
	}
}

// lockedBuffer collects log output from several goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// refusingDB answers an SSLRequest with "S" and a TLS handshake, then
// rejects the login with PostgreSQL's channel binding error.
func refusingDB(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				var req [8]byte
				if _, err := io.ReadFull(nc, req[:]); err != nil {
					return
				}
				if _, err := nc.Write([]byte{'S'}); err != nil {
					return
				}
				tc := tls.Server(nc, &tls.Config{Certificates: []tls.Certificate{cert}})
				if _, err := newReader(tc).startup(); err != nil {
					return
				}
				w := bufio.NewWriter(tc)
				_ = writeMsg(w, 'E', errorResponse("FATAL", "08P01", "SCRAM channel binding check failed"))
				_ = w.Flush()
			}()
		}
	}()
	return ln.Addr().String()
}

// TestChannelBindingHint: with TLS on both sides, a login that fails on
// channel binding gets a hint that says why and what to do, and the proxy
// warns once at the start when its certificate is not PostgreSQL's.
func TestChannelBindingHint(t *testing.T) {
	db := newPKI(t, "127.0.0.1")
	proxyPKI := newPKI(t, "127.0.0.1")
	addr := refusingDB(t, db.cert)
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		cert      tls.Certificate
		clientTLS string
		hint      bool
		warn      bool
	}{
		{"own certificate", proxyPKI.cert, "sslmode=require", true, true},
		{"client without TLS", proxyPKI.cert, "sslmode=disable", false, true},
		{"PostgreSQL's certificate", db.cert, "sslmode=require", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs lockedBuffer
			h := newHarness(t, map[string]string{tableName("px_cbind"): "id int PRIMARY KEY"}, func(c *Config) {
				c.Upstream = addr
				c.UpstreamTLS = &tls.Config{RootCAs: db.pool}
				c.ClientTLS = &tls.Config{Certificates: []tls.Certificate{tc.cert}}
				c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			for range 2 {
				_, err := pgx.Connect(ctx, h.url(tc.clientTLS))
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Message != "SCRAM channel binding check failed" {
					t.Fatalf("want PostgreSQL's error, got %v", err)
				}
				if got := strings.Contains(pgErr.Hint, "channel_binding=disable"); got != tc.hint {
					t.Fatalf("hint %q, want one: %v", pgErr.Hint, tc.hint)
				}
			}
			warnings := strings.Count(logs.String(), "is not PostgreSQL's")
			if (warnings == 1) != tc.warn || warnings > 1 {
				t.Fatalf("%d warnings about the certificate, want %v (once)", warnings, tc.warn)
			}
		})
	}
}

func TestWithChannelBindingHint(t *testing.T) {
	other := errorResponse("FATAL", "28P01", "password authentication failed for user \"x\"")
	if got := withChannelBindingHint(other); !bytes.Equal(got, other) {
		t.Fatal("another error must stay as it is")
	}
	cb := errorResponse("FATAL", "08P01", "SCRAM channel binding check failed")
	got := withChannelBindingHint(cb)
	sev, code := errorFields(got)
	if sev != "FATAL" || code != "08P01" || !bytes.Contains(got, []byte("Hisowatch proxy: TLS ends at the proxy")) ||
		!bytes.HasSuffix(got, []byte{0, 0}) {
		t.Fatalf("bad message %q", got)
	}
	if again := withChannelBindingHint(got); !bytes.Equal(again, got) {
		t.Fatal("a message with a hint must stay as it is")
	}
}
