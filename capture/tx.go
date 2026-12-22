package capture

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/trace"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
	"github.com/DCchoudhury15/isowatch/history"
)

// ErrTxControl is returned when BEGIN, COMMIT or ROLLBACK is sent as SQL.
// Use Tx.Commit and Tx.Rollback instead, so IsoWatch knows the outcome.
var ErrTxControl = errors.New("isowatch: use Tx.Commit or Tx.Rollback instead of sending transaction control SQL")

type savepoint struct {
	name   string
	writes int
}

// Tx is a pgx transaction that records what it reads and writes.
// Like pgx.Tx, it must not be used from several goroutines at once.
type Tx struct {
	m        *Monitor
	tx       pgx.Tx
	beginCtx context.Context
	txn      history.Txn
	stmt     int
	// The SQL of each statement index, as the app sent it: in origs for
	// the first few, then in queries.
	origs    []string
	origBuf  [4]string
	queries  map[string]int
	keyIn    []byte // see decode
	lastIn   []byte
	lastKey  string
	inBuf    [2][24]byte // first room for keyIn and lastIn
	rl       rowList     // parsed lists of rows, reused
	sps      []savepoint
	done     bool
	cut      bool        // reads past Config.MaxReads were not recorded
	predStmt int         // 1 + the last statement whose reads by condition were recorded
	checks   []checkRead // the last reads an INSERT may check, see check.go
	nchecks  int         // reads noted so far
	run      *checkRun   // the INSERT being run with checks, if any
}

// Option changes how one transaction is started.
type Option func(*options)

type options struct {
	name string
}

// WithName labels the transaction, for example "deposit". The name shows up
// in alerts, can be ignored with checker.Options.IgnoreNames, and is what
// Protect works on. Use one name per kind of transaction, not per request.
func WithName(name string) Option {
	return func(o *options) { o.name = name }
}

// buildOptions applies o. Without WithName, the name comes from ctx (see
// WithNameContext), so an explicit WithName always wins.
func buildOptions(ctx context.Context, o []Option) options {
	var out options
	for _, f := range o {
		f(&out)
	}
	if out.name == "" {
		out.name = NameFromContext(ctx)
	}
	return out
}

// Begin starts a transaction. The span in ctx (if any) becomes the parent
// of the IsoWatch span, which links anomalies to your request traces.
//
// If the transaction's name is protected (see Protect), it runs at
// SERIALIZABLE. Begin does not retry; use Do for automatic retries.
func (m *Monitor) Begin(ctx context.Context, db TxStarter, opts pgx.TxOptions, o ...Option) (*Tx, error) {
	bo := buildOptions(ctx, o)
	if bo.name != "" && m.IsProtected(bo.name) {
		opts.IsoLevel = pgx.Serializable
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	iso := isoName(opts.IsoLevel)
	if iso == "" {
		iso = m.defaultIso
	}
	t := &Tx{
		m:        m,
		tx:       tx,
		beginCtx: ctx,
		txn: history.Txn{
			ID:        newID(),
			Name:      bo.name,
			Source:    m.source,
			Isolation: iso,
			Start:     time.Now(),
		},
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		t.txn.TraceID = sc.TraceID().String()
		t.txn.SpanID = sc.SpanID().String()
	}
	return t, nil
}

// Do runs fn in a transaction and commits it, or rolls back if fn fails or
// panics.
//
// If the transaction's name is protected, it runs at SERIALIZABLE and Do
// retries it when PostgreSQL rejects it with a serialization failure
// (40001) or a deadlock (40P01). fn may then run more than once, so it must
// not do things outside the database that cannot be repeated (like sending
// an email) before the transaction commits.
func (m *Monitor) Do(ctx context.Context, db TxStarter, opts pgx.TxOptions, fn func(*Tx) error, o ...Option) error {
	bo := buildOptions(ctx, o)
	retries := 0
	if bo.name != "" && m.IsProtected(bo.name) {
		retries = m.maxRetries()
	}
	for attempt := 0; ; attempt++ {
		err := m.doOnce(ctx, db, opts, fn, o)
		if err == nil || attempt >= retries || !retryable(err) {
			return err
		}
		m.retried.Add(1)
		if err := sleepBackoff(ctx, attempt); err != nil {
			return err
		}
	}
}

func (m *Monitor) doOnce(ctx context.Context, db TxStarter, opts pgx.TxOptions, fn func(*Tx) error, o []Option) error {
	tx, err := m.Begin(ctx, db, opts, o...)
	if err != nil {
		return err
	}
	// Also when fn panics. A web server recovers from that, and without the
	// rollback the connection would never go back to the pool, with its
	// transaction open and holding locks. After a commit this does nothing.
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Raw returns the underlying pgx.Tx. Statements sent through it are not
// tracked.
func (t *Tx) Raw() pgx.Tx { return t.tx }

// Conn returns the underlying connection.
func (t *Tx) Conn() *pgx.Conn { return t.tx.Conn() }

// prepare expands pgx query options and decides how to run a statement.
func (t *Tx) prepare(ctx context.Context, sql string, args []any) (string, []any, *rewrite.Plan, error) {
	return t.m.prepare(ctx, t.tx.Conn(), sql, args)
}

// after updates savepoint and isolation bookkeeping once a statement that
// was run unchanged has succeeded.
func (t *Tx) after(p *rewrite.Plan) {
	switch p.Kind {
	case rewrite.Savepoint:
		t.sps = append(t.sps, savepoint{name: p.Name, writes: len(t.txn.Writes)})
	case rewrite.Release:
		for i := len(t.sps) - 1; i >= 0; i-- {
			if t.sps[i].name == p.Name {
				t.sps = t.sps[:i]
				break
			}
		}
	case rewrite.RollbackTo:
		// Writes made after the savepoint were undone, so forget them.
		// Reads stay: the application may still have used what it read.
		for i := len(t.sps) - 1; i >= 0; i-- {
			if t.sps[i].name == p.Name {
				t.txn.Writes = t.txn.Writes[:t.sps[i].writes]
				t.sps = t.sps[:i+1]
				t.forgetUndoneOwn()
				break
			}
		}
	}
	if p.SetsIsolation {
		t.txn.Isolation = "" // no longer sure, so never call anything "unexpected"
	}
}

// forgetUndoneOwn removes, from the rows that reads by condition list as
// the transaction's own, the versions a rollback to a savepoint undid. No
// other transaction could ever see them, so no read missed them.
func (t *Tx) forgetUndoneOwn() {
	for i := range t.txn.Preds {
		own := t.txn.Preds[i].Own
		if len(own) == 0 {
			continue
		}
		kept := own[:0]
		for _, o := range own {
			for _, w := range t.txn.Writes {
				if w.NewXmin == o.Xmin && w.NewKey == o.Key && w.Table == o.Table {
					kept = append(kept, o)
					break
				}
			}
		}
		clear(own[len(kept):])
		t.txn.Preds[i].Own = kept
	}
}

// queryIndex stores normalized SQL once per transaction. normalized is the
// plan's copy of it, if it has one.
func (t *Tx) queryIndex(original, normalized string) int {
	if t.queries != nil {
		if q, ok := t.queries[original]; ok {
			return q
		}
	} else {
		for i, o := range t.origs {
			if o == original {
				return i
			}
		}
	}
	q := len(t.txn.Statements)
	if normalized == "" {
		normalized = rewrite.Normalize(original)
	}
	if t.txn.Statements == nil {
		t.txn.Statements = make([]string, 0, 4)
	}
	t.txn.Statements = append(t.txn.Statements, normalized)
	switch {
	case t.queries != nil:
		t.queries[original] = q
	case len(t.origs) < len(t.origBuf):
		if t.origs == nil {
			t.origs = t.origBuf[:0]
		}
		t.origs = append(t.origs, original)
	default:
		t.queries = make(map[string]int, 2*len(t.origs))
		for i, o := range t.origs {
			t.queries[o] = i
		}
		t.queries[original] = q
		t.origs = nil
	}
	return q
}

// Exec runs a statement and returns its command tag.
func (t *Tx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	run, runArgs, p, err := t.prepare(ctx, sql, args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	switch p.Kind {
	case rewrite.Forbidden:
		return pgconn.CommandTag{}, ErrTxControl
	case rewrite.Read, rewrite.AggRead, rewrite.Write:
		rows, err := t.query(ctx, sql, run, runArgs, p)
		if err != nil {
			return pgconn.CommandTag{}, err
		}
		for rows.Next() {
		}
		rows.Close()
		return rows.CommandTag(), rows.Err()
	}
	if p.Kind == rewrite.Untracked {
		t.m.countUntracked(p)
	}
	tag, err := t.tx.Exec(ctx, run, runArgs...)
	if err == nil {
		t.after(p)
	}
	return tag, err
}

// Query runs a statement and returns its rows. Hidden columns are removed.
func (t *Tx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	run, runArgs, p, err := t.prepare(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	switch p.Kind {
	case rewrite.Forbidden:
		return nil, ErrTxControl
	case rewrite.Read, rewrite.AggRead, rewrite.Write:
		return t.query(ctx, sql, run, runArgs, p)
	}
	if p.Kind == rewrite.Untracked {
		t.m.countUntracked(p)
	}
	rows, err := t.tx.Query(ctx, run, runArgs...)
	if err != nil {
		return nil, err
	}
	if p.Kind == rewrite.Untracked && !p.SetsIsolation {
		return rows, nil
	}
	// Savepoint and SET commands return no rows. Read them to completion so
	// we only update our bookkeeping if they succeeded.
	for rows.Next() {
	}
	rows.Close()
	if rows.Err() == nil {
		t.after(p)
	}
	return rows, rows.Err()
}

func (t *Tx) query(ctx context.Context, original, run string, args []any, p *rewrite.Plan) (pgx.Rows, error) {
	if p.Insert && t.nchecks > 0 {
		// An INSERT after reads of its table: check their conditions on
		// the new rows (see check.go).
		if cp, extra := t.checksFor(p, len(params(args))); cp != p {
			run, p = cp.SQL, cp
			args = append(args[:len(args):len(args)], extra...)
		}
	}
	inner, err := t.tx.Query(ctx, run, args...)
	if err != nil {
		return nil, err
	}
	t.m.tracked.Add(1)
	r := &rows{inner: inner, t: t, plan: p, stmt: t.stmt, q: t.queryIndex(original, p.Normalized)}
	if p.Snap > 0 {
		r.pids = predIDs(p, goArgs(params(args)))
	}
	t.noteRead(original, p, params(args), r.stmt, r.q)
	t.stmt++
	return r, nil
}

// params drops the pgx options that prepare put in front of the
// arguments, leaving the values of $1, $2...
func params(args []any) []any {
	for len(args) > 0 {
		if _, ok := args[0].(pgx.QueryExecMode); !ok {
			break
		}
		args = args[1:]
	}
	return args
}

// QueryRow runs a statement and returns its first row.
func (t *Tx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	rs, err := t.Query(ctx, sql, args...)
	return &row{rows: rs, err: err}
}

// Commit commits the transaction. Only a successful commit is reported.
func (t *Tx) Commit(ctx context.Context) error {
	if t.done {
		return pgx.ErrTxClosed
	}
	err := t.tx.Commit(ctx)
	t.done = true
	if err != nil {
		return err
	}
	t.txn.Commit = time.Now()
	t.m.committed.Add(1)
	if len(t.txn.Reads) > 0 || len(t.txn.Writes) > 0 {
		txn := t.txn
		t.m.cfg.Sink.Emit(t.beginCtx, &txn)
	}
	return nil
}

// Rollback rolls back the transaction. Nothing is reported.
func (t *Tx) Rollback(ctx context.Context) error {
	t.done = true
	return t.tx.Rollback(ctx)
}

// record turns the hidden column values of one row into reads or writes.
// ids name the statement's conditions (see predIDs).
func (t *Tx) record(p *rewrite.Plan, stmt, q int, hidden [][]byte, ids []string) {
	// Lists of rows come once per statement: in every row of a RETURNING,
	// or only in the first row of a SELECT that can return many. The
	// statement's writes are recorded before its reads by condition, so a
	// row it wrote (the first write of the transaction gives its xid) is
	// known to be its own when a list shows it.
	lists := (len(p.Preds) > 0 || len(p.WriteLists) > 0) && t.predStmt != stmt+1 && hasLists(p, hidden)
	if lists {
		t.predStmt = stmt + 1
		t.recordWriteLists(p, stmt, q, hidden)
		defer t.recordPreds(p, stmt, q, hidden, ids)
	}
	if p.Kind == rewrite.AggRead {
		return
	}
	pos := 0
	for _, g := range p.Groups {
		n := 1 + len(g.Table.PK)
		switch p.Kind {
		case rewrite.Read:
			x, key, ok := t.decode(hidden[pos : pos+n])
			pos += n
			if !ok || t.txn.Owns(x) {
				continue // NULL from an outer join, or our own write
			}
			if t.full() {
				continue
			}
			t.txn.Reads = append(t.txn.Reads, history.Read{
				Table: g.Table.QualifiedName(), Key: key, Xmin: x, Stmt: stmt, Q: q,
			})
		case rewrite.Write:
			t.addWrite(g.Table, hidden[pos:pos+n], hidden[pos+n:pos+2*n], stmt, q)
			pos += 2 * n
		}
	}
	if len(p.Checks) > 0 {
		t.recordChecks(p, hidden)
	}
}

// addWrite records one written row from its old and new "xmin, pk..."
// values; a side that is all NULL does not exist.
func (t *Tx) addWrite(tbl *rewrite.Table, oldVals, newVals [][]byte, stmt, q int) {
	oldX, oldKey, hasOld := t.decode(oldVals)
	newX, newKey, hasNew := t.decode(newVals)
	if !hasOld && !hasNew {
		return
	}
	w := history.Write{Table: tbl.QualifiedName(), Stmt: stmt, Q: q}
	if hasOld {
		w.OldXmin, w.OldKey = oldX, oldKey
	}
	if hasNew {
		w.NewXmin, w.NewKey = newX, newKey
		if !t.txn.Owns(newX) {
			// The xmin of a version we just wrote is our own xid (or a
			// savepoint's sub-xid).
			t.txn.Xids = append(t.txn.Xids, newX)
		}
	}
	t.txn.Writes = append(t.txn.Writes, w)
}

// hasLists reports whether this row carries the statement's lists of rows.
func hasLists(p *rewrite.Plan, hidden [][]byte) bool {
	for _, pr := range p.Preds {
		if pr.Col < len(hidden) && hidden[pr.Col] != nil {
			return true
		}
	}
	for _, w := range p.WriteLists {
		if w.Col < len(hidden) && hidden[w.Col] != nil {
			return true
		}
	}
	return false
}

// full reports whether the transaction already recorded Config.MaxReads
// reads. The first time, it counts the transaction in Stats.ReadsCut.
func (t *Tx) full() bool {
	if t.m.maxReads < 0 || len(t.txn.Reads) < t.m.maxReads {
		return false
	}
	if !t.cut {
		t.cut = true
		t.m.readsCut.Add(1)
	}
	return true
}

// decode reads "xmin, pk1, pk2..." text values.
func (t *Tx) decode(vals [][]byte) (uint32, string, bool) {
	if len(vals) == 0 || vals[0] == nil {
		return 0, "", false
	}
	x, ok := parseXmin(vals[0])
	if !ok {
		return 0, "", false
	}
	// A read and an update of the same row give the same key: keep the
	// last one.
	if t.keyIn == nil {
		t.keyIn, t.lastIn = t.inBuf[0][:0], t.inBuf[1][:0]
	}
	t.keyIn = keyInput(t.keyIn[:0], vals[1:])
	if t.lastKey == "" || !bytes.Equal(t.keyIn, t.lastIn) {
		t.lastKey = t.m.keyOf(vals[1:], t.keyIn)
		t.lastIn = append(t.lastIn[:0], t.keyIn...)
	}
	return x, t.lastKey, true
}

// parseXmin reads a decimal xid of at most 32 bits, as strconv.ParseUint
// does, without making a string.
func parseXmin(b []byte) (uint32, bool) {
	if len(b) == 0 || len(b) > 10 {
		return 0, false
	}
	var x uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		x = x*10 + uint64(c-'0')
	}
	if x > math.MaxUint32 {
		return 0, false
	}
	return uint32(x), true
}
