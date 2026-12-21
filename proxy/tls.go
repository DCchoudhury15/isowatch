package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// TLS on both sides of the proxy.
//
// Clients: with Config.ClientTLS set, an SSLRequest gets "S" and a TLS
// handshake, and a client that starts TLS at once (PostgreSQL 17 "direct"
// TLS, which must offer the ALPN protocol "postgresql") is accepted too.
// Without it the proxy answers "N", as before.
//
// Upstream: with Config.UpstreamTLS set, the proxy sends an SSLRequest to
// PostgreSQL after it connects and does the TLS handshake on "S".

// alpn is the protocol name PostgreSQL uses in TLS ALPN.
const alpn = "postgresql"

// tlsRecordHandshake is the first byte of a TLS ClientHello. A client that
// starts TLS at once sends it where a startup packet would begin.
const tlsRecordHandshake = 0x16

var (
	errDataAfterSSLRequest = errors.New("isowatch proxy: data after SSLRequest, before the TLS handshake")
	errNoALPN              = errors.New(`isowatch proxy: direct TLS without the ALPN protocol "postgresql"`)
	errSecondRequest       = errors.New("isowatch proxy: encryption request on an encrypted connection")
)

// serverTLS returns the config for client connections: a copy of cfg that
// offers the ALPN protocol "postgresql" and at least TLS 1.2 (PostgreSQL's
// default minimum).
func serverTLS(cfg *tls.Config) *tls.Config {
	c := cfg.Clone()
	if !slices.Contains(c.NextProtos, alpn) {
		c.NextProtos = append(c.NextProtos, alpn)
	}
	if c.MinVersion == 0 {
		c.MinVersion = tls.VersionTLS12
	}
	return c
}

// clientTLS returns the config for the connection to PostgreSQL. Without a
// ServerName, the host of upstream is checked against the certificate.
func clientTLS(cfg *tls.Config, upstream string) *tls.Config {
	c := cfg.Clone()
	if c.ServerName == "" {
		if host, _, err := net.SplitHostPort(upstream); err == nil {
			c.ServerName = host
		}
	}
	if !slices.Contains(c.NextProtos, alpn) {
		c.NextProtos = append(c.NextProtos, alpn)
	}
	if c.MinVersion == 0 {
		c.MinVersion = tls.VersionTLS12
	}
	return c
}

// bufferedConn reads what a bufio.Reader already holds before it reads the
// connection: the start of a direct TLS handshake was read while looking
// for a startup packet.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// startTLS does the TLS handshake with the client. direct: the client
// started TLS without an SSLRequest, and its first bytes are in the reader.
func (c *conn) startTLS(direct bool) error {
	var raw net.Conn = c.client
	if c.cr.r.Buffered() > 0 {
		raw = bufferedConn{c.client, c.cr.r}
	}
	tc := tls.Server(raw, c.p.serverTLS)
	ctx, cancel := context.WithTimeout(context.Background(), c.p.cfg.DialTimeout)
	defer cancel()
	if err := tc.HandshakeContext(ctx); err != nil {
		c.p.log.Debug("isowatch proxy: TLS handshake with a client failed", "client", c.client.RemoteAddr().String(), "err", err)
		return err
	}
	if direct && tc.ConnectionState().NegotiatedProtocol != alpn {
		return errNoALPN
	}
	c.cs = tc
	c.cr = newReader(tc)
	return nil
}

// dialUpstream connects to PostgreSQL, with TLS when Config.UpstreamTLS is
// set.
func (p *Proxy) dialUpstream() (net.Conn, error) {
	nc, err := net.DialTimeout("tcp", p.cfg.Upstream, p.cfg.DialTimeout)
	if err != nil || p.upstreamTLS == nil {
		return nc, err
	}
	if err := nc.SetDeadline(time.Now().Add(p.cfg.DialTimeout)); err != nil {
		nc.Close()
		return nil, err
	}
	var req [8]byte
	binary.BigEndian.PutUint32(req[0:4], 8)
	binary.BigEndian.PutUint32(req[4:8], codeSSLRequest)
	var answer [1]byte
	if _, err := nc.Write(req[:]); err != nil {
		nc.Close()
		return nil, err
	}
	// Exactly one byte: anything after "S" belongs to the TLS handshake.
	if _, err := io.ReadFull(nc, answer[:]); err != nil {
		nc.Close()
		return nil, err
	}
	switch answer[0] {
	case 'S':
		tc := tls.Client(nc, p.upstreamTLS)
		if err := tc.Handshake(); err != nil {
			nc.Close()
			return nil, fmt.Errorf("TLS with the database: %w", err)
		}
		if err := nc.SetDeadline(time.Time{}); err != nil {
			nc.Close()
			return nil, err
		}
		p.certOnce.Do(func() { p.compareCertificates(tc.ConnectionState()) })
		return tc, nil
	case 'N':
		if p.cfg.UpstreamTLSFallback {
			if err := nc.SetDeadline(time.Time{}); err != nil {
				nc.Close()
				return nil, err
			}
			return nc, nil
		}
		nc.Close()
		return nil, errors.New("the database does not accept TLS")
	}
	nc.Close()
	return nil, fmt.Errorf("unexpected answer %q to SSLRequest", answer[0])
}

// SCRAM channel binding (SCRAM-SHA-256-PLUS, used by libpq and pgx by
// default on a TLS connection) binds the login to the certificate the client
// sees. With TLS on both sides of the proxy, the client sees the proxy's
// certificate and PostgreSQL checks against its own, so the login fails
// unless the proxy uses PostgreSQL's certificate and key. The proxy cannot
// change the exchange: the binding is signed with the password.
const channelBindingHint = "isowatch proxy: TLS ends at the proxy, so SCRAM channel binding sees the proxy's " +
	"certificate, not PostgreSQL's. Give the proxy PostgreSQL's own certificate and key, " +
	"or connect with channel_binding=disable."

// compareCertificates warns once when the proxy's certificate for clients is
// not the one PostgreSQL uses, since channel binding then fails.
func (p *Proxy) compareCertificates(upstream tls.ConnectionState) {
	if p.serverTLS == nil || len(upstream.PeerCertificates) == 0 {
		return
	}
	var own *tls.Certificate
	switch {
	case len(p.serverTLS.Certificates) > 0:
		own = &p.serverTLS.Certificates[0]
	case p.serverTLS.GetCertificate != nil:
		own, _ = p.serverTLS.GetCertificate(&tls.ClientHelloInfo{})
	}
	if own == nil || len(own.Certificate) == 0 || bytes.Equal(own.Certificate[0], upstream.PeerCertificates[0].Raw) {
		return
	}
	p.log.Warn("isowatch proxy: the certificate for clients is not PostgreSQL's, so clients that use SCRAM channel " +
		"binding (the default in libpq and pgx over TLS) cannot log in. Give the proxy PostgreSQL's certificate " +
		"and key, or have those clients set channel_binding=disable.")
}

// withChannelBindingHint adds a hint to PostgreSQL's error when a login
// failed on channel binding while TLS is on both sides.
func withChannelBindingHint(body []byte) []byte {
	var msg string
	hint := false
	for b := body; len(b) > 1; {
		f := b[0]
		v, rest, err := cstring(b[1:])
		if err != nil {
			return body
		}
		switch f {
		case 'M':
			msg = v
		case 'H':
			hint = true
		}
		b = rest
	}
	if hint || !strings.Contains(msg, "channel binding") || len(body) == 0 || body[len(body)-1] != 0 {
		return body
	}
	out := append([]byte{}, body[:len(body)-1]...)
	out = append(out, 'H')
	out = append(out, channelBindingHint...)
	return append(out, 0, 0)
}

// KeyPair is a certificate and key loaded from files. It loads them again
// when either file changes, so a renewed certificate is used for new
// connections without a restart. Use GetCertificate in a tls.Config.
type KeyPair struct {
	certFile, keyFile string

	mu         sync.Mutex
	cert       *tls.Certificate
	certStamp  fileStamp
	keyStamp   fileStamp
	lastReload error
}

type fileStamp struct {
	mod  time.Time
	size int64
}

func stampOf(name string) (fileStamp, error) {
	fi, err := os.Stat(name)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{fi.ModTime(), fi.Size()}, nil
}

// LoadKeyPair loads a PEM certificate (chain) and its key.
func LoadKeyPair(certFile, keyFile string) (*KeyPair, error) {
	k := &KeyPair{certFile: certFile, keyFile: keyFile}
	if err := k.load(); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *KeyPair) load() error {
	cs, err := stampOf(k.certFile)
	if err != nil {
		return err
	}
	ks, err := stampOf(k.keyFile)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(k.certFile, k.keyFile)
	if err != nil {
		return err
	}
	k.cert, k.certStamp, k.keyStamp = &cert, cs, ks
	return nil
}

// GetCertificate returns the certificate, after loading the files again if
// either changed. If they cannot be loaded (for example while a renewal has
// written one file but not yet the other), the last good certificate is
// used and the next handshake tries again.
func (k *KeyPair) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	cs, err1 := stampOf(k.certFile)
	ks, err2 := stampOf(k.keyFile)
	if err1 == nil && err2 == nil && (cs != k.certStamp || ks != k.keyStamp) {
		k.lastReload = k.load()
	}
	return k.cert, nil
}

// Err returns the error of the last reload, or nil if it worked.
func (k *KeyPair) Err() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.lastReload
}
