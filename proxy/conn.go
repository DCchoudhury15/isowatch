package proxy

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DCchoudhury15/isowatch/capture"
	"github.com/DCchoudhury15/isowatch/capture/rewrite"
)

// stmtInfo is what the proxy knows about one SQL string: its plan, its
// effect on the transaction, and its sqlcommenter tags.
type stmtInfo struct {
	plan     *rewrite.Plan
	ctl      control
	meta     *meta
	original string   // the SQL without comments, as recorded in the history
	comments []string // put back after the rewritten SQL
	sql      string   // the SQL as the client sent it
	params   []byte   // Parse: the parameter types part of the message
	// otherPath: planned for a connection with another search_path than the
	// Monitor's. Only the client side uses it.
	otherPath bool
	// gone: the proxy closed it to prepare it again (see reprepare), so
	// PostgreSQL does not have it. It matters when that Parse then fails and
	// the name means this statement again. Guarded by conn.stmtMu.
	gone bool
}

func (i *stmtInfo) tracked() bool {
	if i == nil {
		return false
	}
	k := i.plan.Kind
	return k == rewrite.Read || k == rewrite.AggRead || k == rewrite.Write
}

// withPlan returns the same statement with another plan.
func (i *stmtInfo) withPlan(p *rewrite.Plan) *stmtInfo {
	return &stmtInfo{plan: p, ctl: i.ctl, meta: i.meta, original: i.original,
		comments: i.comments, sql: i.sql, params: i.params, otherPath: i.otherPath}
}

// portal is one run of a statement: a Bind (extended protocol) or a Query
// (simple protocol). The client side sets info. The other fields belong to
// the server side.
type portal struct {
	info *stmtInfo
	// Parameter values from Bind, when the plan's reads by condition
	// need them (see capture.Recorder.StatementArgs).
	args   [][]byte
	argsOK bool

	// checks: the reads whose conditions an INSERT carries, see check.go.
	// sentArgs: the values of a read an INSERT may check. Both are set by
	// the client side before the entry is queued.
	checks   []carried
	sentArgs [][]byte

	started bool
	rec     *capture.Recorder
	stmt    capture.Stmt
}

// entry is one client message that PostgreSQL will answer. PostgreSQL
// answers in order, so the server side matches each reply to the entry at
// the head of the queue.
type entry struct {
	typ    byte      // 'P' Parse, 'B' Bind, 'D' Describe, 'E' Execute, 'C' Close, 'S' Sync, 'Q' Query, 'F' FunctionCall
	target byte      // Describe and Close: 'S' statement or 'P' portal
	name   string    // Parse and Close: the statement name
	info   *stmtInfo // Parse: the new statement; Describe: what is described
	prev   *stmtInfo // Parse and Close: what the name meant before
	portal *portal   // Execute and Query

	pathChange bool                 // may change search_path
	restore    map[string]*stmtInfo // statements a DEALLOCATE or DISCARD removed
	internal   bool                 // sent by the proxy itself: the reply is not forwarded
}

// conn is one client connection and its server connection. Two goroutines
// work on it: clientLoop (client to server) and serverLoop (server to
// client).
type conn struct {
	p      *Proxy
	client net.Conn // the TCP connection; closing it ends a TLS session on it too
	cs     net.Conn // what the client side reads and writes: client, or TLS on it
	// bothTLS: TLS from the client and to PostgreSQL, so SCRAM channel
	// binding can only work if both use the same certificate.
	bothTLS bool

	mu        sync.Mutex
	server    net.Conn
	closeOnce sync.Once

	cr, sr *reader
	cw, sw *bufio.Writer

	q queue

	// Prepared statements by name. The client side changes them as it
	// sends Parse, Close and DEALLOCATE; the server side undoes a change
	// that PostgreSQL rejected or skipped.
	stmtMu sync.Mutex
	stmts  map[string]*stmtInfo

	// Client side only.
	portals map[string]*portal
	sent    []sentRead // reads an INSERT may check, see check.go
	nsent   int

	// search_path: how many statements that may change it were sent and are
	// not followed by a ReadyForQuery yet, and whether the server reported
	// another one than the Monitor's. PostgreSQL reports a change right
	// before ReadyForQuery, not when the statement completes.
	pathPending atomic.Int32
	pathOther   atomic.Bool
	pathSeen    atomic.Bool // pathOther was true at some time

	// Server side only.
	started    bool  // the first ReadyForQuery has been seen
	pathDone   int32 // answered statements still counted in pathPending
	tx         txState
	sessionIso string // default isolation of new transactions on this connection
	startIso   string // the same, as the connection started
	rowBuf     []byte
}

// errDesync ends a connection whose replies no longer match the requests.
var errDesync = errors.New("isowatch proxy: lost track of the protocol")

func (c *conn) close() {
	c.closeOnce.Do(func() {
		c.client.Close()
		c.mu.Lock()
		if c.server != nil {
			c.server.Close()
		}
		c.mu.Unlock()
	})
}

func (c *conn) serve() {
	defer c.close()
	defer c.contain()
	c.cs = c.client
	c.cr = newReader(c.client)
	_ = c.client.SetReadDeadline(time.Now().Add(startupTimeout))
	pkt, err := c.readStartup()
	if err != nil {
		return
	}
	_ = c.client.SetReadDeadline(time.Time{})
	code := binary.BigEndian.Uint32(pkt[4:8])
	server, err := c.p.dialUpstream()
	if err != nil {
		c.p.log.Warn("isowatch proxy: cannot reach the database", "upstream", c.p.cfg.Upstream, "err", err)
		if code != codeCancelRequest {
			w := bufio.NewWriter(c.cs)
			_ = writeMsg(w, 'E', errorResponse("FATAL", "08006", "isowatch proxy: cannot reach the database"))
			_ = w.Flush()
		}
		return
	}
	c.mu.Lock()
	c.server = server
	c.mu.Unlock()
	_, upTLS := server.(*tls.Conn)
	c.bothTLS = upTLS && c.cs != c.client
	if code == codeCancelRequest {
		_, _ = server.Write(pkt)
		// PostgreSQL closes the connection after reading the request.
		_, _ = io.Copy(io.Discard, server)
		return
	}

	params := startupParams(pkt)
	c.sessionIso = c.p.cfg.Monitor.DefaultIsolation()
	if iso, ok := startupIso(params); ok {
		c.sessionIso = iso
	}
	c.startIso = c.sessionIso
	c.stmts = map[string]*stmtInfo{}
	c.portals = map[string]*portal{}
	c.sr = newReader(server)
	c.cw = bufio.NewWriterSize(c.cs, 64<<10)
	c.sw = bufio.NewWriterSize(server, 64<<10)
	if _, err := c.sw.Write(pkt); err != nil {
		return
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer c.contain()
		c.clientDone(c.clientLoop())
	}()
	err = c.serverLoop()
	c.close()
	<-done
	if errors.Is(err, errDesync) {
		c.p.desyncs.Add(1)
	}
}

// clientDone passes the end of the client's side on to PostgreSQL, which
// then does what it does for a client without a proxy: it answers what was
// sent before, rolls back an open transaction and ends the session. An app
// that is killed would otherwise leave its transaction open, with its locks.
func (c *conn) clientDone(err error) {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		half, ok := c.server.(interface{ CloseWrite() error })
		if ok && c.sw.Flush() == nil && half.CloseWrite() == nil {
			return // serverLoop ends when PostgreSQL closes its side
		}
	}
	c.close()
}

// contain is deferred by both goroutines of a connection. If a bug makes one
// of them panic, only this connection ends, not every app's.
func (c *conn) contain() {
	if r := recover(); r != nil {
		c.p.log.Error("isowatch proxy: closing a connection after an internal error",
			"panic", r, "client", c.client.RemoteAddr().String(), "stack", string(debug.Stack()))
		c.p.desyncs.Add(1)
		c.close()
	}
}

// startupTimeout is how long a client may take to send its startup packet.
// PostgreSQL gives up after one minute too (authentication_timeout), but it
// does not know about the client before that packet. A variable for tests.
var startupTimeout = time.Minute

// readStartup reads the first packet: a StartupMessage or a CancelRequest.
// An SSLRequest gets "S" and a TLS handshake when ClientTLS is set, else
// "N"; a GSSENCRequest gets "N". The client then goes on (over TLS, or
// without encryption) or gives up, depending on its settings.
func (c *conn) readStartup() ([]byte, error) {
	secure := false
	for {
		if !secure && c.p.serverTLS != nil {
			first, err := c.cr.r.Peek(1)
			if err != nil {
				return nil, err
			}
			if first[0] == tlsRecordHandshake {
				if err := c.startTLS(true); err != nil {
					return nil, err
				}
				secure = true
				continue
			}
		}
		pkt, err := c.cr.startup()
		if err != nil {
			return nil, err
		}
		switch binary.BigEndian.Uint32(pkt[4:8]) {
		case codeSSLRequest, codeGSSENCRequest:
			if secure {
				return nil, errSecondRequest
			}
			if binary.BigEndian.Uint32(pkt[4:8]) == codeGSSENCRequest || c.p.serverTLS == nil {
				if _, err := c.client.Write([]byte{'N'}); err != nil {
					return nil, err
				}
				continue
			}
			// Bytes sent before the handshake would be read as if they
			// came over TLS (CVE-2021-23214 in PostgreSQL).
			if c.cr.r.Buffered() > 0 {
				return nil, errDataAfterSSLRequest
			}
			if _, err := c.client.Write([]byte{'S'}); err != nil {
				return nil, err
			}
			if err := c.startTLS(false); err != nil {
				return nil, err
			}
			secure = true
			continue
		case codeCancelRequest:
			return pkt, nil
		}
		if !secure && c.p.cfg.RequireTLS {
			w := bufio.NewWriter(c.client)
			_ = writeMsg(w, 'E', errorResponse("FATAL", "28000", "isowatch proxy: TLS is required"))
			_ = w.Flush()
			return nil, errors.New("isowatch proxy: client without TLS")
		}
		return pkt, nil
	}
}

// clientLoop forwards client messages to the server, rewriting statements
// on watched tables.
func (c *conn) clientLoop() error {
	for {
		if !c.cr.buffered() {
			if err := c.sw.Flush(); err != nil {
				return err
			}
		}
		typ, body, err := c.cr.next()
		if err != nil {
			return err
		}
		if err := c.fromClient(typ, body); err != nil {
			return err
		}
		if typ == 'X' {
			return c.sw.Flush()
		}
	}
}

// serverLoop forwards server messages to the client, removing hidden
// columns and recording what the transactions read and wrote.
func (c *conn) serverLoop() error {
	for {
		if !c.sr.buffered() {
			if err := c.cw.Flush(); err != nil {
				return err
			}
		}
		typ, body, err := c.sr.next()
		if err != nil {
			_ = c.cw.Flush()
			return err
		}
		if err := c.fromServer(typ, body); err != nil {
			return err
		}
	}
}

func (c *conn) desync(format string, args ...any) error {
	c.p.log.Error("isowatch proxy: closing a connection, a reply from PostgreSQL did not match the request it answers",
		"detail", fmt.Sprintf(format, args...), "client", c.client.RemoteAddr().String())
	return errDesync
}
