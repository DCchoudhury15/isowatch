// Package capture records what each database transaction read and wrote,
// so IsoWatch can check it for isolation anomalies.
//
// Use it in place of starting a pgx transaction yourself:
//
//	mon, err := capture.New(ctx, pool, capture.Config{
//		Tables: []string{"accounts"},
//		Sink:   capture.NewOTelSink(nil),
//	})
//	tx, err := mon.Begin(ctx, pool, pgx.TxOptions{})
//	... tx.QueryRow / tx.Exec / tx.Query as usual ...
//	err = tx.Commit(ctx)
//
// It needs PostgreSQL 18 or newer, because it uses RETURNING old.xmin to see
// exactly which row version each write replaced.
package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
	"github.com/DCchoudhury15/isowatch/protection"
)

// KeyMode decides how primary key values are stored.
type KeyMode int

const (
	// HashKeys stores a short hash of the key. Equal keys still match, but
	// the real values (which may be emails or other personal data) never
	// leave your app. This is the default.
	HashKeys KeyMode = iota
	// RawKeys stores key values as text, joined with "|". Easier to read
	// in alerts. Use it only when keys are not sensitive.
	RawKeys
)

// Config configures a Monitor.
type Config struct {
	// Tables to watch, like "accounts" or "billing.ledger". Each must be a
	// normal table with a primary key.
	Tables []string
	// Sink receives each committed transaction. Required.
	Sink Sink
	// KeyMode decides how keys are stored. Default: HashKeys.
	KeyMode KeyMode
	// MaxRetries is how many times Do retries a protected transaction that
	// PostgreSQL rejected with a serialization failure. Default: 20.
	MaxRetries int
	// ProtectionStore keeps protected names where every replica (and the
	// IsoWatch collector) can read and write them, for example
	// protection.NewPostgres(pool, ""). See Monitor.Protect. Default: none,
	// so protection lives in the memory of this process only.
	ProtectionStore protection.Store
	// ProtectionPoll is how often the store is read. Default: 5s.
	ProtectionPoll time.Duration
	// ProtectFor is how long a name stays protected after ProtectFrom
	// protects it. Then it runs at the normal level again: if the race was
	// fixed in the meantime, nothing more happens; if not, IsoWatch sees it
	// again and protects the name again. Names given to Protect have no
	// end. Default: 0, no end (until Unprotect).
	ProtectFor time.Duration
	// WatchAll also watches every plain table with a primary key outside
	// pg_catalog and information_schema, as it exists when New runs. Tables
	// without a primary key and partitioned tables are skipped, not an
	// error: see Monitor.SkippedTables. Tables may then be empty. The
	// ProtectionStore's own table is never watched.
	WatchAll bool
	// ExcludeTables are never watched. Each entry is "schema.table",
	// "table" (in any schema) or "schema.*" (a whole schema).
	ExcludeTables []string
	// Logger receives problems IsoWatch works around without failing your
	// app (such as a protection store it cannot reach), a note about tables
	// WatchAll skipped, and the coverage report every ReportEvery.
	// Default: none.
	Logger *slog.Logger
	// ReportEvery is how often the coverage report is logged to Logger.
	// 0 turns it off. Call Monitor.Close to stop it.
	ReportEvery time.Duration
	// Source names the PostgreSQL cluster in every transaction, so row
	// versions from two clusters that send to one collector never match.
	// Default: the cluster's system identifier (from pg_control_system()).
	// Set it yourself when two clusters are physical copies of each other,
	// for example staging restored from a disk snapshot of production:
	// copies keep the system identifier and the xmin of every row.
	Source string
	// MaxReads is the most rows one transaction records as read. A
	// transaction that reads more (a report, an export, a big count(*))
	// would otherwise make a history of megabytes, in your app's memory and
	// on the way to the collector. Rows past the limit are not recorded,
	// which can hide an anomaly but never invent one, and Stats.ReadsCut
	// counts such transactions. Default: 10,000. -1 means no limit.
	MaxReads int
}

// Querier is the small part of pgx (Conn or Pool) that New needs.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// TxStarter starts transactions. *pgx.Conn and *pgxpool.Pool both work.
type TxStarter interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Stats are running counters for a Monitor.
type Stats struct {
	Committed int64            // transactions sent to the sink
	Retried   int64            // retries of protected transactions
	Protected []string         // names currently protected
	Tracked   int64            // statements rewritten and recorded
	Untracked int64            // statements run unchanged
	Reasons   map[string]int64 // why statements were untracked
	ReadsCut  int64            // transactions that read more than Config.MaxReads rows
}

// Monitor holds the watched tables and settings. It is safe to share.
type Monitor struct {
	cfg        Config
	tables     map[string]*rewrite.Table // "schema.name" -> table
	defaultIso string
	source     string // Config.Source, or the cluster's system identifier
	maxReads   int    // Config.MaxReads with the default applied; -1 is no limit
	readsCut   atomic.Int64

	// The search_path the tables were found with, and the schema named like
	// the Monitor's role, if there is one (see path.go).
	searchPath, ownSchema string
	paths                 smallCache[bool] // what SamePath said
	pathPlans             *rewrite.Cache   // plans of PlanQualified
	pathLog               sync.Once

	plans *rewrite.Cache
	// Conditions of SELECTs and INSERTs with checks added (see check.go).
	checkOfs   smallCache[[]rewrite.Pred]
	checkPlans smallCache[*rewrite.Plan]

	committed, tracked, untracked, retried atomic.Int64
	reasonMu                               sync.Mutex
	protected                              sync.Map // name -> struct{}
	reasons                                map[string]int64
	prot                                   *protector // set when Config.ProtectionStore is used

	cov     coverage       // see coverage.go
	skipped []SkippedTable // tables WatchAll found but could not watch
}

// Close stops the Monitor's background work: following the protection
// store (names protected or unprotected just before Close are written to
// the store first, waiting at most a few seconds) and the periodic coverage
// report. It does not close any pool. The Monitor keeps working after
// Close, with the protected names it last knew. It is safe to call more
// than once.
func (m *Monitor) Close() {
	m.stopProtection()
	m.stopReports()
}

// Source returns the name of the PostgreSQL cluster that this Monitor puts
// in every transaction: Config.Source, or else the cluster's system
// identifier.
func (m *Monitor) Source() string { return m.source }

// ErrUnsupportedServer is returned when PostgreSQL is older than 18.
var ErrUnsupportedServer = errors.New("isowatch: PostgreSQL 18 or newer is required (it needs RETURNING old.xmin)")

const tableInfoSQL = `
SELECT n.nspname, c.relname, c.relkind::text,
       coalesce((SELECT array_agg(a.attname::text ORDER BY k.ord)
                 FROM pg_index i
                 CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
                 JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
                 WHERE i.indrelid = c.oid AND i.indisprimary), '{}'::text[]),
       coalesce(to_regclass(quote_ident(c.relname)) = c.oid, false),
       ` + columnsSQL + `,
       c.relrowsecurity
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.oid = to_regclass($1)`

// columnsSQL lists the columns of table c, for telling which table a bare
// column name in a subquery belongs to.
const columnsSQL = `coalesce((SELECT array_agg(a.attname::text ORDER BY a.attnum)
                 FROM pg_attribute a
                 WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped), '{}'::text[])`

// serverInfoSQL reads the version, the default isolation level, whether the
// role may call pg_control_system(), and what a name without a schema means
// (see path.go). systemIDSQL is only run when the role may call that
// function: PostgreSQL checks the permission when a query starts, even
// inside a CASE branch that is never taken, and an error would abort the
// caller's transaction if db is one.
const (
	serverInfoSQL = `
SELECT current_setting('server_version_num')::int,
       current_setting('default_transaction_isolation'),
       has_function_privilege('pg_control_system()', 'execute'),
       current_setting('search_path'),
       coalesce((SELECT nspname::text FROM pg_namespace WHERE nspname = current_user), '')`
	systemIDSQL = `SELECT system_identifier::text FROM pg_control_system()`
)

// New checks the database and the watched tables and returns a Monitor.
func New(ctx context.Context, db Querier, cfg Config) (*Monitor, error) {
	if cfg.Sink == nil {
		return nil, errors.New("isowatch: Config.Sink is required")
	}
	if len(cfg.Tables) == 0 && !cfg.WatchAll {
		return nil, errors.New("isowatch: Config.Tables is empty")
	}
	var version int
	var iso, sysID, searchPath, ownSchema string
	var canReadID bool
	err := db.QueryRow(ctx, serverInfoSQL).Scan(&version, &iso, &canReadID, &searchPath, &ownSchema)
	if err != nil {
		return nil, fmt.Errorf("isowatch: reading server settings: %w", err)
	}
	if version < 180000 {
		return nil, ErrUnsupportedServer
	}
	if canReadID && cfg.Source == "" {
		if err := db.QueryRow(ctx, systemIDSQL).Scan(&sysID); err != nil {
			return nil, fmt.Errorf("isowatch: reading the cluster's system identifier: %w", err)
		}
	}
	m := &Monitor{
		cfg:        cfg,
		tables:     map[string]*rewrite.Table{},
		defaultIso: iso,
		source:     cfg.Source,
		maxReads:   cfg.MaxReads,
		searchPath: searchPath,
		ownSchema:  ownSchema,
		paths:      smallCache[bool]{size: planCacheSize},
		pathPlans:  rewrite.NewCache(planCacheSize),
		plans:      rewrite.NewCache(planCacheSize),
		checkOfs:   smallCache[[]rewrite.Pred]{size: planCacheSize},
		checkPlans: smallCache[*rewrite.Plan]{size: planCacheSize / 4},
		reasons:    map[string]int64{},
	}
	if m.maxReads == 0 {
		m.maxReads = 10_000
	}
	if m.source == "" {
		m.source = sysID
		if sysID == "" && cfg.Logger != nil {
			cfg.Logger.Warn("isowatch: cannot read the cluster's system identifier (no EXECUTE on pg_control_system()); set Config.Source if several clusters send to one collector")
		}
	}
	for _, name := range cfg.Tables {
		var schema, rel, kind string
		var pk, cols []string
		var unqualified, rls bool
		err := db.QueryRow(ctx, tableInfoSQL, name).Scan(&schema, &rel, &kind, &pk, &unqualified, &cols, &rls)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("isowatch: table %q not found", name)
		}
		if err != nil {
			return nil, fmt.Errorf("isowatch: reading table %q: %w", name, err)
		}
		if kind != "r" {
			return nil, fmt.Errorf("isowatch: %q is not a plain table (views and partitioned tables are not supported yet)", name)
		}
		if len(pk) == 0 {
			return nil, fmt.Errorf("isowatch: table %q has no primary key", name)
		}
		t := &rewrite.Table{Schema: schema, Name: rel, PK: pk, Unqualified: unqualified, Columns: cols, RowSecurity: rls, Qualified: schema + "." + rel}
		m.tables[t.QualifiedName()] = t
	}
	// Tables first: startProtection checks that the protection table is
	// not watched.
	if err := m.loadTables(ctx, db); err != nil {
		return nil, err
	}
	if err := m.startProtection(ctx); err != nil {
		return nil, err
	}
	m.startReports()
	return m, nil
}

// Lookup implements rewrite.Catalog.
func (m *Monitor) Lookup(schema, name string) (*rewrite.Table, bool) {
	if schema != "" {
		t, ok := m.tables[schema+"."+name]
		return t, ok
	}
	for _, t := range m.tables {
		if t.Unqualified && t.Name == name {
			return t, true
		}
	}
	return nil, false
}

const planCacheSize = 2048

func (m *Monitor) plan(sql string) *rewrite.Plan {
	return m.plans.Plan(sql, func(sql string) *rewrite.Plan { return rewrite.MakeWith(sql, m, m.RewriteOptions()) })
}

// RewriteOptions are the options the Monitor plans statements with. An
// aggregate lists at most one row more than Config.MaxReads, so PostgreSQL
// stops early and a cut is still seen.
func (m *Monitor) RewriteOptions() rewrite.Options {
	if m.maxReads < 0 {
		return rewrite.Options{}
	}
	return rewrite.Options{MaxAggRows: m.maxReads + 1}
}

func (m *Monitor) countUntracked(p *rewrite.Plan) {
	m.untracked.Add(1)
	m.reasonMu.Lock()
	m.reasons[p.Reason]++
	m.reasonMu.Unlock()
	m.cov.add(p)
}

// Stats returns a snapshot of the counters.
func (m *Monitor) Stats() Stats {
	m.reasonMu.Lock()
	r := make(map[string]int64, len(m.reasons))
	for k, v := range m.reasons {
		r[k] = v
	}
	m.reasonMu.Unlock()
	return Stats{
		Committed: m.committed.Load(),
		Retried:   m.retried.Load(),
		Protected: m.Protected(),
		Tracked:   m.tracked.Load(),
		Untracked: m.untracked.Load(),
		Reasons:   r,
		ReadsCut:  m.readsCut.Load(),
	}
}

// key turns primary key values into the stored key.
// keyInput appends "len:value;" for each key value to buf. The length
// prefix keeps ["a;", "b"] and ["a", ";b"] apart. It is what a hashed key
// hashes, and names the key in Tx's one-key cache.
func keyInput(buf []byte, vals [][]byte) []byte {
	for _, v := range vals {
		buf = strconv.AppendInt(buf, int64(len(v)), 10)
		buf = append(buf, ':')
		buf = append(buf, v...)
		buf = append(buf, ';')
	}
	return buf
}

// keyOf returns the key of primary key values: the first 16 hex digits of
// the sha256 of in (their keyInput), or with RawKeys the values joined
// with "|".
func (m *Monitor) keyOf(vals [][]byte, in []byte) string {
	if m.cfg.KeyMode == RawKeys {
		var sb strings.Builder
		n := len(vals) - 1
		for _, v := range vals {
			n += len(v)
		}
		sb.Grow(n)
		for i, v := range vals {
			if i > 0 {
				sb.WriteByte('|')
			}
			sb.Write(v)
		}
		return sb.String()
	}
	sum := sha256.Sum256(in)
	var out [16]byte
	hex.Encode(out[:], sum[:8])
	return string(out[:])
}

func isoName(l pgx.TxIsoLevel) string {
	switch l {
	case pgx.Serializable:
		return "serializable"
	case pgx.RepeatableRead:
		return "repeatable read"
	case pgx.ReadCommitted, pgx.ReadUncommitted:
		// PostgreSQL runs read uncommitted as read committed.
		return "read committed"
	}
	return ""
}
