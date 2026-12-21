package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// files is a CA, and a certificate for name signed by it, written as PEM
// files.
type files struct {
	ca, cert, key string
	pool          *x509.CertPool
	pair          tls.Certificate
}

func newFiles(t *testing.T, name string, usage x509.ExtKeyUsage) files {
	t.Helper()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name},
		DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	f := files{ca: filepath.Join(dir, "ca.pem"), cert: filepath.Join(dir, "tls.crt"), key: filepath.Join(dir, "tls.key"),
		pool: x509.NewCertPool()}
	f.pool.AddCert(caCert)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	for name, b := range map[string][]byte{f.ca: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		f.cert: certPEM, f.key: keyPEM} {
		if err := os.WriteFile(name, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if f.pair, err = tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatal(err)
	}
	return f
}

// handshake runs a TLS handshake over loopback and returns the client's
// and the server's error.
func handshake(t *testing.T, client, server *tls.Config) (clientErr, serverErr error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	errc := make(chan error, 1)
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			errc <- err
			return
		}
		defer nc.Close()
		s := tls.Server(nc, server)
		err = s.Handshake()
		if err == nil {
			// TLS 1.3 checks a client certificate after the client's
			// handshake has returned: read to see the result.
			_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = s.Read(make([]byte, 1))
		}
		errc <- err
	}()
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := tls.Client(nc, client)
	clientErr = c.Handshake()
	if clientErr == nil {
		_, _ = c.Write([]byte{1})
	}
	c.Close()
	return clientErr, <-errc
}

func TestTLSFlags(t *testing.T) {
	base := []string{"-upstream", "db:5432", "-dsn", "postgres://db/app", "-tables", "accounts"}
	for _, tc := range []struct {
		args []string
		bad  string // part of the error, or "" for no error
	}{
		{nil, ""},
		{[]string{"-tls-cert", "c.pem", "-tls-key", "k.pem", "-tls-require"}, ""},
		{[]string{"-tls-cert", "c.pem"}, "go together"},
		{[]string{"-tls-require"}, "needs -tls-cert"},
		{[]string{"-upstream-sslmode", "verify-full", "-upstream-sslrootcert", "ca.pem"}, ""},
		{[]string{"-upstream-sslmode", "allow"}, "must be disable"},
		{[]string{"-upstream-sslrootcert", "ca.pem"}, "other than disable"},
		{[]string{"-upstream-sslmode", "require", "-upstream-sslcert", "c.pem"}, "go together"},
	} {
		_, err := parseFlags(append(append([]string{}, base...), tc.args...))
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("%v: %v", tc.args, err)
		case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
			t.Errorf("%v: want an error with %q, got %v", tc.args, tc.bad, err)
		}
	}
}

// TestUpstreamSSLModes: each -upstream-sslmode checks what libpq's does,
// against a server whose certificate is for db.internal.
func TestUpstreamSSLModes(t *testing.T) {
	srv := newFiles(t, "db.internal", x509.ExtKeyUsageServerAuth)
	other := newFiles(t, "db.internal", x509.ExtKeyUsageServerAuth)
	server := &tls.Config{Certificates: []tls.Certificate{srv.pair}}
	for _, tc := range []struct {
		mode, root, host string
		ok               bool
	}{
		{"require", "", "10.0.0.5", true},             // encrypted, nothing checked
		{"prefer", "", "10.0.0.5", true},              // the same, with a fallback
		{"require", srv.ca, "10.0.0.5", true},         // with a CA file: like verify-ca
		{"require", other.ca, "10.0.0.5", false},      // ... so another CA fails
		{"verify-ca", srv.ca, "10.0.0.5", true},       // the chain, not the name
		{"verify-ca", other.ca, "db.internal", false}, // another CA
		{"verify-full", srv.ca, "10.0.0.5", false},    // the name must match
		{"verify-full", srv.ca, "db.internal", true},
		{"verify-full", other.ca, "db.internal", false},
	} {
		o := options{upSSLMode: tc.mode, upRootCert: tc.root}
		cfg, fallback, err := upstreamTLS(o)
		if err != nil {
			t.Fatal(err)
		}
		if fallback != (tc.mode == "prefer") {
			t.Errorf("%s: fallback %v", tc.mode, fallback)
		}
		cfg.ServerName = tc.host // what the proxy takes from -upstream
		cerr, _ := handshake(t, cfg, server)
		if (cerr == nil) != tc.ok {
			t.Errorf("%s root=%v host=%s: handshake error %v, want ok=%v", tc.mode, tc.root != "", tc.host, cerr, tc.ok)
		}
	}
	if cfg, _, _ := upstreamTLS(options{upSSLMode: "disable"}); cfg != nil {
		t.Error("disable must give no TLS config")
	}
}

// TestUpstreamClientCertificate: -upstream-sslcert is sent to a database
// that asks for a client certificate.
func TestUpstreamClientCertificate(t *testing.T) {
	srv := newFiles(t, "db.internal", x509.ExtKeyUsageServerAuth)
	cli := newFiles(t, "isowatch", x509.ExtKeyUsageClientAuth)
	server := &tls.Config{Certificates: []tls.Certificate{srv.pair}, ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs: cli.pool}
	with, _, err := upstreamTLS(options{upSSLMode: "verify-full", upRootCert: srv.ca, upCert: cli.cert, upKey: cli.key})
	if err != nil {
		t.Fatal(err)
	}
	with.ServerName = "db.internal"
	if cerr, serr := handshake(t, with, server); cerr != nil || serr != nil {
		t.Fatalf("with a client certificate: client %v, server %v", cerr, serr)
	}
	without, _, _ := upstreamTLS(options{upSSLMode: "verify-full", upRootCert: srv.ca})
	without.ServerName = "db.internal"
	cerr, serr := handshake(t, without, server)
	if cerr == nil && serr == nil {
		t.Fatal("without a client certificate the server must refuse")
	}
}

func TestClientTLSFiles(t *testing.T) {
	if cfg, err := clientTLS(options{}); cfg != nil || err != nil {
		t.Fatalf("no -tls-cert: want no config, got %v %v", cfg, err)
	}
	f := newFiles(t, "proxy.internal", x509.ExtKeyUsageServerAuth)
	cfg, err := clientTLS(options{tlsCert: f.cert, tlsKey: f.key})
	if err != nil {
		t.Fatal(err)
	}
	if cerr, _ := handshake(t, &tls.Config{RootCAs: f.pool, ServerName: "proxy.internal"}, cfg); cerr != nil {
		t.Fatal(cerr)
	}
	if _, err := clientTLS(options{tlsCert: f.cert, tlsKey: f.cert}); err == nil {
		t.Fatal("a certificate file as the key must fail")
	}
}
