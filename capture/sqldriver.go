package capture

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
)

// WrapConnector returns c with IsoWatch tracking, for apps that use
// database/sql, and so for GORM, sqlx, ent and bun. It works with any
// PostgreSQL driver that can run queries with a context (pgx's stdlib and
// lib/pq both can):
//
//	connector := stdlib.GetConnector(*pgxConfig) // or pq.NewConnector(dsn)
//	db := sql.OpenDB(mon.WrapConnector(connector))
//
// It tracks the same things as Wrap: statements in a transaction started
// with db.BeginTx, and statements run on their own as one-statement
// transactions, with the name from WithNameContext and the trace and span
// from the statement's ctx. Hidden columns are removed before the rows
// reach database/sql, so the app sees exactly what it asked for.
//
// A transaction whose name is protected (see Protect) starts at
// SERIALIZABLE. Retrying it when PostgreSQL rejects it is up to the app;
// DoSQL does that for you.
//
// Sending BEGIN, COMMIT or ROLLBACK as SQL text is allowed, but IsoWatch
// then stops tracking that connection, because it can no longer tell where
// transactions start and end.
func (m *Monitor) WrapConnector(c driver.Connector) driver.Connector {
	return &sqlConnector{m: m, inner: c}
}

// WrapDriver returns d with IsoWatch tracking, for code that registers a
// driver by name:
//
//	sql.Register("postgres-isowatch", mon.WrapDriver(&stdlib.Driver{}))
//	db, err := sql.Open("postgres-isowatch", dsn)
//
// WrapConnector is simpler when you can use sql.OpenDB.
func (m *Monitor) WrapDriver(d driver.Driver) driver.Driver {
	return &sqlDriver{m: m, inner: d}
}

// DoSQL runs fn in a database/sql transaction and commits it, or rolls back
// if fn fails. Give the transaction a name with WithNameContext. If the name
// is protected, the transaction runs at SERIALIZABLE and DoSQL retries it
// when PostgreSQL rejects it with a serialization failure (40001) or a
// deadlock (40P01), like Do. fn may then run more than once.
//
// db should be opened with WrapConnector or WrapDriver, so the transaction
// is tracked.
func (m *Monitor) DoSQL(ctx context.Context, db *sql.DB, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	retries := 0
	if name := NameFromContext(ctx); name != "" && m.IsProtected(name) {
		retries = m.maxRetries()
	}
	for attempt := 0; ; attempt++ {
		err := doSQLOnce(ctx, db, opts, fn)
		if err == nil || attempt >= retries || !retryableSQL(err) {
			return err
		}
		m.retried.Add(1)
		if err := sleepBackoff(ctx, attempt); err != nil {
			return err
		}
	}
}

func doSQLOnce(ctx context.Context, db *sql.DB, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // also when fn panics, see doOnce
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// retryableSQL is retryable for any driver whose errors report their SQL
// state: pgx (*pgconn.PgError) and lib/pq (*pq.Error) both do.
func retryableSQL(err error) bool {
	var e interface{ SQLState() string }
	if errors.As(err, &e) {
		return e.SQLState() == "40001" || e.SQLState() == "40P01"
	}
	return false
}

// sqlIsoName names a database/sql isolation level the way PostgreSQL does.
// "" means the server default.
func sqlIsoName(l driver.IsolationLevel) (string, bool) {
	switch sql.IsolationLevel(l) {
	case sql.LevelDefault:
		return "", true
	case sql.LevelReadUncommitted, sql.LevelReadCommitted:
		// PostgreSQL runs read uncommitted as read committed.
		return "read committed", true
	case sql.LevelRepeatableRead:
		return "repeatable read", true
	case sql.LevelSerializable:
		return "serializable", true
	}
	return "", false
}

// setTrace copies the span in ctx to the transaction.
func setTrace(ctx context.Context, r *Recorder) {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.Txn().TraceID = sc.TraceID().String()
		r.Txn().SpanID = sc.SpanID().String()
	}
}

// --- driver and connector ---------------------------------------------------

type sqlDriver struct {
	m     *Monitor
	inner driver.Driver
}

func (d *sqlDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &sqlConn{m: d.m, inner: c}, nil
}

// OpenConnector lets database/sql open connections with a context.
func (d *sqlDriver) OpenConnector(name string) (driver.Connector, error) {
	if dc, ok := d.inner.(driver.DriverContext); ok {
		c, err := dc.OpenConnector(name)
		if err != nil {
			return nil, err
		}
		return &sqlConnector{m: d.m, inner: c}, nil
	}
	return &sqlConnector{m: d.m, inner: dsnConnector{name: name, d: d.inner}}, nil
}

type dsnConnector struct {
	name string
	d    driver.Driver
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.d.Open(c.name) }
func (c dsnConnector) Driver() driver.Driver                        { return c.d }

type sqlConnector struct {
	m     *Monitor
	inner driver.Connector
}

func (c *sqlConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &sqlConn{m: c.m, inner: conn}, nil
}

func (c *sqlConnector) Driver() driver.Driver { return &sqlDriver{m: c.m, inner: c.inner.Driver()} }

// Close closes the inner connector if it has a Close method. sql.DB.Close
// calls it.
func (c *sqlConnector) Close() error {
	if cl, ok := c.inner.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

// --- connection ---------------------------------------------------------------

// sqlConn is one connection. database/sql never uses a connection from two
// goroutines at once, so it needs no lock.
type sqlConn struct {
	m     *Monitor
	inner driver.Conn
	tx    *sqlTx // the open transaction, nil outside one
	// off is set once BEGIN, COMMIT or ROLLBACK was sent as SQL. From then
	// on nothing on this connection is tracked: IsoWatch can no longer tell
	// which statements belong together, and a wrong guess could invent an
	// anomaly.
	off bool
	// For drivers that do not tell the connection's search_path: whether it
	// is known, and whether it is not the Monitor's (see otherPath).
	pathKnown, pathOther bool
}

var (
	_ driver.Conn               = (*sqlConn)(nil)
	_ driver.ConnBeginTx        = (*sqlConn)(nil)
	_ driver.ConnPrepareContext = (*sqlConn)(nil)
	_ driver.ExecerContext      = (*sqlConn)(nil)
	_ driver.QueryerContext     = (*sqlConn)(nil)
	_ driver.NamedValueChecker  = (*sqlConn)(nil)
	_ driver.Pinger             = (*sqlConn)(nil)
	_ driver.SessionResetter    = (*sqlConn)(nil)
	_ driver.Validator          = (*sqlConn)(nil)
)

// plan decides how to run query on this connection. It is called right
// before a statement runs, and when one is prepared.
func (c *sqlConn) plan(ctx context.Context, query string) *rewrite.Plan {
	if c.off {
		c.pathKnown = false
		return c.m.unchangedPlan(query, "transaction control sent as SQL on this connection")
	}
	p := c.m.Plan(query)
	if p.Kind == rewrite.Forbidden {
		c.off = true
		if c.tx != nil {
			c.tx.rec = nil // its statements can no longer be trusted
		}
		return c.m.unchangedPlan(query, "transaction control sent as SQL on this connection")
	}
	if tracks(p) && c.otherPath(ctx) {
		p = c.m.PlanQualified(query)
	}
	c.notePath(query, p)
	return p
}

// otherPath reports whether the connection has another search_path than the
// Monitor's (see path.go). pgx's driver knows the path. With other drivers
// PostgreSQL is asked, once per connection and again after a statement that
// may have changed it.
func (c *sqlConn) otherPath(ctx context.Context) bool {
	if x, ok := c.inner.(pgxConn); ok {
		return c.m.otherPath(x.Conn())
	}
	if !c.pathKnown {
		path, err := c.showPath(ctx)
		if err != nil {
			return true // not sure, for example in a transaction that failed
		}
		c.pathKnown, c.pathOther = true, !c.m.SamePath(path)
	}
	return c.pathOther
}

// pgxConn is a connection of pgx's database/sql driver.
type pgxConn interface{ Conn() *pgx.Conn }

// changesPath finds statements that may change search_path. It may find too
// many: PostgreSQL is then only asked once more.
var changesPath = regexp.MustCompile(`(?i)search_path|set_config|\b(reset|discard)\b`)

// notePath is called when a statement is about to run. Afterwards the path
// has to be read again if the statement may change it. A SET in a
// transaction can also be undone when the transaction ends, or when it
// rolls back to a savepoint.
func (c *sqlConn) notePath(query string, p *rewrite.Plan) {
	if _, ok := c.inner.(pgxConn); ok {
		return
	}
	if changesPath.MatchString(query) {
		c.pathKnown = false
		if c.tx != nil {
			c.tx.path = true
		}
	}
	if p.Kind == rewrite.RollbackTo && c.tx != nil && c.tx.path {
		c.pathKnown = false
	}
}

func (c *sqlConn) showPath(ctx context.Context) (string, error) {
	const show = "SHOW search_path"
	var rows driver.Rows
	err := driver.ErrSkip
	if q, ok := c.inner.(driver.QueryerContext); ok {
		rows, err = q.QueryContext(ctx, show, nil)
	}
	if errors.Is(err, driver.ErrSkip) {
		st, perr := c.prepareInner(ctx, show)
		if perr != nil {
			return "", perr
		}
		defer st.Close()
		rows, err = stmtQuery(ctx, st, nil)
	}
	if err != nil {
		return "", err
	}
	v := make([]driver.Value, 1)
	err = rows.Next(v)
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return string(hiddenText(v)[0]), err
}

// recorder returns where a tracked statement is recorded: the open
// transaction, or a new one-statement transaction (auto is true).
func (c *sqlConn) recorder(ctx context.Context) (r *Recorder, auto bool) {
	if c.tx != nil {
		return c.tx.rec, false
	}
	r = c.m.NewRecorder()
	r.Txn().Name = NameFromContext(ctx)
	setTrace(ctx, r)
	return r, true
}

// after updates the transaction's bookkeeping once a statement that was
// run unchanged succeeded.
func (c *sqlConn) after(p *rewrite.Plan) {
	if c.tx == nil || c.tx.rec == nil {
		return
	}
	c.tx.rec.Done(p)
	if p.SetsIsolation {
		c.tx.rec.Txn().Isolation = "" // no longer sure, so never call anything "unexpected"
	}
}

// needsAfter reports whether a statement run unchanged changes the
// bookkeeping when it succeeds.
func needsAfter(p *rewrite.Plan) bool {
	switch p.Kind {
	case rewrite.Savepoint, rewrite.Release, rewrite.RollbackTo:
		return true
	}
	return p.SetsIsolation
}

func (c *sqlConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *sqlConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	p := c.plan(ctx, query)
	st, err := c.prepareInner(ctx, p.SQL)
	if err != nil {
		return nil, err
	}
	return &sqlStmt{c: c, inner: st, query: query, plan: p}, nil
}

func (c *sqlConn) prepareInner(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.inner.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.inner.Prepare(query)
}

func (c *sqlConn) Close() error { return c.inner.Close() }

func (c *sqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *sqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	name := NameFromContext(ctx)
	if name != "" && c.m.IsProtected(name) {
		opts.Isolation = driver.IsolationLevel(sql.LevelSerializable)
	}
	var itx driver.Tx
	var err error
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		itx, err = bt.BeginTx(ctx, opts)
	} else {
		// What database/sql does for drivers without BeginTx.
		if opts.Isolation != driver.IsolationLevel(sql.LevelDefault) {
			return nil, errors.New("sql: driver does not support non-default isolation level")
		}
		if opts.ReadOnly {
			return nil, errors.New("sql: driver does not support read-only transactions")
		}
		itx, err = c.inner.Begin()
	}
	if err != nil {
		return nil, err
	}
	t := &sqlTx{c: c, inner: itx, ctx: ctx}
	if !c.off {
		r := c.m.NewRecorder()
		r.Txn().Name = name
		if iso, known := sqlIsoName(opts.Isolation); !known {
			r.Txn().Isolation = "" // a level PostgreSQL has no name for: unknown
		} else if iso != "" {
			r.Txn().Isolation = iso
		}
		setTrace(ctx, r)
		t.rec = r
	}
	c.tx = t
	return t, nil
}

func (c *sqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	p := c.plan(ctx, query)
	q, canQuery := c.inner.(driver.QueryerContext)
	if tracks(p) && !canQuery {
		// database/sql then prepares the statement, and sqlStmt tracks it.
		return nil, driver.ErrSkip
	}
	if !tracks(p) {
		ex, ok := c.inner.(driver.ExecerContext)
		if !ok {
			return nil, driver.ErrSkip // prepared instead, see above
		}
		if p.Kind == rewrite.Untracked {
			c.m.CountUntracked(p)
		}
		res, err := ex.ExecContext(ctx, query, args)
		if err == nil {
			c.after(p)
		}
		return res, err
	}
	rows, err := c.track(ctx, query, p, args, func(sql string, args []driver.NamedValue) (driver.Rows, error) {
		return q.QueryContext(ctx, sql, args)
	})
	if err != nil {
		return nil, err
	}
	return drain(rows)
}

func (c *sqlConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip // database/sql prepares it instead
	}
	p := c.plan(ctx, query)
	if !tracks(p) {
		if p.Kind == rewrite.Untracked {
			c.m.CountUntracked(p)
		}
		rows, err := q.QueryContext(ctx, query, args)
		if err != nil || !needsAfter(p) {
			return rows, err
		}
		return &afterRows{Rows: rows, done: func() { c.after(p) }}, nil
	}
	return c.track(ctx, query, p, args, func(sql string, args []driver.NamedValue) (driver.Rows, error) {
		return q.QueryContext(ctx, sql, args)
	})
}

// track runs a rewritten statement and returns rows that record it. run
// sends SQL with arguments. An INSERT after reads of its table is sent
// with their conditions added (see check.go).
func (c *sqlConn) track(ctx context.Context, original string, p *rewrite.Plan, args []driver.NamedValue, run func(string, []driver.NamedValue) (driver.Rows, error)) (*sqlRows, error) {
	rec, auto := c.recorder(ctx)
	sql, all := p.SQL, args
	if p.Insert && rec.t.nchecks > 0 {
		if cp, extra := rec.t.checksFor(p, len(args)); cp != p {
			p, sql = cp, cp.SQL
			all = make([]driver.NamedValue, len(args), len(args)+len(extra))
			copy(all, args)
			for i, v := range extra {
				all = append(all, driver.NamedValue{Ordinal: len(args) + i + 1, Value: v})
			}
		}
	}
	return c.record(ctx, rec, auto, original, p, args, func() (driver.Rows, error) { return run(sql, all) })
}

// trackPrepared runs a prepared statement, whose SQL cannot change: an
// INSERT is run without checks.
func (c *sqlConn) trackPrepared(ctx context.Context, original string, p *rewrite.Plan, args []driver.NamedValue, run func() (driver.Rows, error)) (*sqlRows, error) {
	rec, auto := c.recorder(ctx)
	rec.t.run = nil
	return c.record(ctx, rec, auto, original, p, args, run)
}

func (c *sqlConn) record(ctx context.Context, rec *Recorder, auto bool, original string, p *rewrite.Plan, args []driver.NamedValue, run func() (driver.Rows, error)) (*sqlRows, error) {
	inner, err := run()
	if err != nil {
		return nil, err
	}
	var s Stmt
	if NeedsArgs(p) {
		s = rec.statement(original, p, namedArgs(args))
	} else {
		s = rec.Statement(original, p)
	}
	if !auto && noteable(p) {
		if vals, ok := sqlArgs(args); ok {
			rec.t.noteRead(original, p, vals, s.n, s.q)
		}
	}
	return &sqlRows{inner: inner, rec: rec, plan: p, s: s, auto: auto, ctx: ctx}, nil
}

// namedArgs returns the arg function for database/sql parameters. Named
// parameters are not used by PostgreSQL drivers; one makes the values
// unknown.
func namedArgs(args []driver.NamedValue) func(int) ([]byte, bool) {
	return func(n int) ([]byte, bool) {
		for _, a := range args {
			if a.Ordinal == n {
				if a.Name != "" {
					return nil, false
				}
				return argBytes(a.Value, 0)
			}
		}
		return nil, false
	}
}

func (c *sqlConn) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := c.inner.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip // database/sql's default conversion
}

func (c *sqlConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *sqlConn) ResetSession(ctx context.Context) error {
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *sqlConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

// --- transaction ----------------------------------------------------------------

type sqlTx struct {
	c     *sqlConn
	inner driver.Tx
	ctx   context.Context // from BeginTx: its span becomes the parent
	rec   *Recorder       // nil when this transaction is not tracked
	path  bool            // it may have changed search_path (see notePath)
}

// Commit commits. Only a commit PostgreSQL confirmed is reported. (Both pgx
// and lib/pq return an error when COMMIT ended in a rollback because the
// transaction had failed.)
func (t *sqlTx) Commit() error {
	err := t.inner.Commit()
	t.end()
	if err == nil && t.rec != nil {
		t.rec.Commit(t.ctx)
	}
	return err
}

func (t *sqlTx) Rollback() error {
	t.end()
	return t.inner.Rollback()
}

func (t *sqlTx) end() {
	t.c.tx = nil
	if t.path {
		t.c.pathKnown = false
	}
}

// --- prepared statement -------------------------------------------------------

type sqlStmt struct {
	c     *sqlConn
	inner driver.Stmt
	query string // as the app wrote it
	plan  *rewrite.Plan
}

var (
	_ driver.StmtExecContext   = (*sqlStmt)(nil)
	_ driver.StmtQueryContext  = (*sqlStmt)(nil)
	_ driver.NamedValueChecker = (*sqlStmt)(nil)
)

func (s *sqlStmt) Close() error  { return s.inner.Close() }
func (s *sqlStmt) NumInput() int { return s.inner.NumInput() }

func (s *sqlStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), named(args))
}

func (s *sqlStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), named(args))
}

// replan prepares the statement again if the connection needs another plan
// now than when it was prepared: with another search_path (see path.go), or
// because it is not tracked any more.
func (s *sqlStmt) replan(ctx context.Context) error {
	p := s.c.plan(ctx, s.query)
	if p.SQL != s.plan.SQL {
		st, err := s.c.prepareInner(ctx, p.SQL)
		if err != nil {
			return err
		}
		_ = s.inner.Close()
		s.inner = st
	}
	s.plan = p
	return nil
}

func (s *sqlStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.replan(ctx); err != nil {
		return nil, err
	}
	if !tracks(s.plan) {
		if s.plan.Kind == rewrite.Untracked {
			s.c.m.CountUntracked(s.plan)
		}
		res, err := stmtExec(ctx, s.inner, args)
		if err == nil {
			s.c.after(s.plan)
		}
		return res, err
	}
	rows, err := s.c.trackPrepared(ctx, s.query, s.plan, args, func() (driver.Rows, error) {
		return stmtQuery(ctx, s.inner, args)
	})
	if err != nil {
		return nil, err
	}
	return drain(rows)
}

func (s *sqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.replan(ctx); err != nil {
		return nil, err
	}
	if !tracks(s.plan) {
		if s.plan.Kind == rewrite.Untracked {
			s.c.m.CountUntracked(s.plan)
		}
		rows, err := stmtQuery(ctx, s.inner, args)
		if err != nil || !needsAfter(s.plan) {
			return rows, err
		}
		return &afterRows{Rows: rows, done: func() { s.c.after(s.plan) }}, nil
	}
	return s.c.trackPrepared(ctx, s.query, s.plan, args, func() (driver.Rows, error) {
		return stmtQuery(ctx, s.inner, args)
	})
}

func (s *sqlStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := s.inner.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return s.c.CheckNamedValue(nv) // what database/sql would try next
}

func stmtExec(ctx context.Context, st driver.Stmt, args []driver.NamedValue) (driver.Result, error) {
	if x, ok := st.(driver.StmtExecContext); ok {
		return x.ExecContext(ctx, args)
	}
	vals, err := values(args)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return st.Exec(vals) //nolint:staticcheck // fallback for old drivers
}

func stmtQuery(ctx context.Context, st driver.Stmt, args []driver.NamedValue) (driver.Rows, error) {
	if x, ok := st.(driver.StmtQueryContext); ok {
		return x.QueryContext(ctx, args)
	}
	vals, err := values(args)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return st.Query(vals) //nolint:staticcheck // fallback for old drivers
}

func named(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

func values(args []driver.NamedValue) ([]driver.Value, error) {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, errors.New("sql: driver does not support the use of Named Parameters")
		}
		out[i] = a.Value
	}
	return out, nil
}

// --- rows ---------------------------------------------------------------------------

// sqlRows hides the columns IsoWatch added and records their values.
type sqlRows struct {
	inner driver.Rows
	rec   *Recorder
	plan  *rewrite.Plan
	s     Stmt
	auto  bool // a one-statement transaction: commit it on Close
	ctx   context.Context

	buf    []driver.Value
	seen   int64 // rows PostgreSQL returned, hidden-only ones included
	failed bool
	closed bool
}

var (
	_ driver.RowsColumnTypeDatabaseTypeName = (*sqlRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*sqlRows)(nil)
	_ driver.RowsColumnTypeNullable         = (*sqlRows)(nil)
	_ driver.RowsColumnTypeLength           = (*sqlRows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*sqlRows)(nil)
)

func (r *sqlRows) Columns() []string {
	all := r.inner.Columns()
	n := len(all) - r.plan.Hidden
	if n < 0 {
		n = 0
	}
	return all[:n]
}

func (r *sqlRows) Next(dest []driver.Value) error {
	if r.buf == nil {
		r.buf = make([]driver.Value, len(r.inner.Columns()))
	}
	for {
		if err := r.inner.Next(r.buf); err != nil {
			if err != io.EOF {
				r.failed = true
			}
			return err
		}
		r.seen++
		n := len(r.buf) - r.plan.Hidden
		if n < 0 {
			continue // not our shape: record nothing, show nothing
		}
		r.rec.Row(r.plan, r.s, hiddenText(r.buf[n:]))
		if r.plan.Kind == rewrite.Write && n == 0 {
			// A write without its own RETURNING returns no rows. These
			// exist only because of our hidden RETURNING columns.
			continue
		}
		copy(dest, r.buf[:n])
		return nil
	}
}

// Close reports a one-statement transaction that ended without an error.
// In autocommit mode PostgreSQL commits the statement before it says the
// statement is complete, so no error means it committed.
func (r *sqlRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	err := r.inner.Close()
	if r.auto && !r.failed && err == nil {
		r.rec.Commit(r.ctx)
	}
	return err
}

func (r *sqlRows) ColumnTypeDatabaseTypeName(i int) string {
	if x, ok := r.inner.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return x.ColumnTypeDatabaseTypeName(i)
	}
	return ""
}

func (r *sqlRows) ColumnTypeScanType(i int) reflect.Type {
	if x, ok := r.inner.(driver.RowsColumnTypeScanType); ok {
		return x.ColumnTypeScanType(i)
	}
	return reflect.TypeOf(new(any)).Elem() // database/sql's default
}

func (r *sqlRows) ColumnTypeNullable(i int) (nullable, ok bool) {
	if x, ok := r.inner.(driver.RowsColumnTypeNullable); ok {
		return x.ColumnTypeNullable(i)
	}
	return false, false
}

func (r *sqlRows) ColumnTypeLength(i int) (int64, bool) {
	if x, ok := r.inner.(driver.RowsColumnTypeLength); ok {
		return x.ColumnTypeLength(i)
	}
	return 0, false
}

func (r *sqlRows) ColumnTypePrecisionScale(i int) (precision, scale int64, ok bool) {
	if x, ok := r.inner.(driver.RowsColumnTypePrecisionScale); ok {
		return x.ColumnTypePrecisionScale(i)
	}
	return 0, 0, false
}

// hiddenText turns the hidden values (all ::text in the SQL) into the text
// bytes Recorder.Row expects. Drivers give text as string (pgx) or []byte.
func hiddenText(vals []driver.Value) [][]byte {
	out := make([][]byte, len(vals))
	for i, v := range vals {
		switch x := v.(type) {
		case nil:
		case string:
			out[i] = []byte(x)
		case []byte:
			out[i] = x
		default:
			out[i] = []byte(fmt.Sprint(x))
		}
	}
	return out
}

// drain reads every row, for Exec. The rows affected are the rows
// PostgreSQL returned: our hidden RETURNING returns one row per row written.
func drain(rows *sqlRows) (driver.Result, error) {
	dest := make([]driver.Value, len(rows.Columns()))
	for {
		err := rows.Next(dest)
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return sqlResult(rows.seen), nil
}

type sqlResult int64

func (sqlResult) LastInsertId() (int64, error) {
	return 0, errors.New("LastInsertId is not supported by PostgreSQL; use RETURNING")
}
func (r sqlResult) RowsAffected() (int64, error) { return int64(r), nil }

// afterRows updates the bookkeeping once a savepoint or SET statement run
// with Query finished without an error.
type afterRows struct {
	driver.Rows
	done   func()
	failed bool
	closed bool
}

func (r *afterRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err != nil && err != io.EOF {
		r.failed = true
	}
	return err
}

func (r *afterRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	err := r.Rows.Close()
	if err == nil && !r.failed {
		r.done()
	}
	return err
}

// --- setup ------------------------------------------------------------------------

// SQLQuerier lets New read the server settings and the watched tables
// through a database/sql DB, for apps that do not use pgx directly:
//
//	raw := sql.OpenDB(connector)
//	mon, err := capture.New(ctx, capture.SQLQuerier(raw), cfg)
//	db := sql.OpenDB(mon.WrapConnector(connector))
func SQLQuerier(db *sql.DB) Querier { return sqlQuerier{db} }

type sqlQuerier struct{ db *sql.DB }

func (q sqlQuerier) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return sqlRow{q.db.QueryRowContext(ctx, query, args...)}
}

type sqlRow struct{ r *sql.Row }

// Scan scans like pgx: sql.ErrNoRows becomes pgx.ErrNoRows, and a text[]
// value can be scanned into a *[]string.
func (r sqlRow) Scan(dest ...any) error {
	tmp := make([]any, len(dest))
	arrays := map[int]*sql.NullString{}
	for i, d := range dest {
		if _, ok := d.(*[]string); ok {
			s := &sql.NullString{}
			arrays[i] = s
			tmp[i] = s
			continue
		}
		tmp[i] = d
	}
	if err := r.r.Scan(tmp...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return pgx.ErrNoRows
		}
		return err
	}
	for i, s := range arrays {
		var list []string
		if s.Valid {
			var err error
			if list, err = parseTextArray(s.String); err != nil {
				return err
			}
		}
		*dest[i].(*[]string) = list
	}
	return nil
}

// parseTextArray parses a one-dimensional PostgreSQL text[] literal like
// {id,"two words","a\"b"}. NULL elements are not expected here (column
// names) and are an error.
func parseTextArray(s string) ([]string, error) {
	bad := fmt.Errorf("isowatch: cannot read text array %q", s)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, bad
	}
	body := s[1 : len(s)-1]
	if body == "" {
		return nil, nil
	}
	var out []string
	for i := 0; ; {
		var el []byte
		if i < len(body) && body[i] == '"' {
			i++
			for i < len(body) && body[i] != '"' {
				if body[i] == '\\' {
					i++
					if i == len(body) {
						return nil, bad
					}
				}
				el = append(el, body[i])
				i++
			}
			if i == len(body) {
				return nil, bad
			}
			i++ // closing quote
		} else {
			j := i
			for j < len(body) && body[j] != ',' {
				j++
			}
			el = []byte(body[i:j])
			if string(el) == "NULL" || len(el) == 0 {
				return nil, bad
			}
			i = j
		}
		out = append(out, string(el))
		if i == len(body) {
			return out, nil
		}
		if body[i] != ',' {
			return nil, bad
		}
		i++
	}
}
