// Package protection keeps the list of protected transaction names in a
// place that every replica of your app can read.
//
// A protected name (like "deposit") runs at SERIALIZABLE and is retried by
// capture.Monitor.Do. Without a store, protection lives in the memory of one
// process: a replica only protects what its own checker saw, and a restart
// forgets everything. With a store, every replica reads the same list, and
// the IsoWatch collector (which sees the traffic of all replicas) can add
// names to it.
//
// Use it through capture.Config.ProtectionStore:
//
//	store, err := protection.NewPostgres(pool, "")  // table isowatch_protected
//	mon, err := capture.New(ctx, pool, capture.Config{
//		Tables:          []string{"accounts"},
//		Sink:            sink,
//		ProtectionStore: store,
//	})
package protection

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Store keeps the set of protected names.
//
// Implementations must be safe for concurrent use. Add of a name that is
// already there and Remove of a name that is not there are not errors.
type Store interface {
	// Add protects a name until the given time; a zero time means until
	// Remove. Adding a name that is already protected keeps the later end,
	// and no end wins over any end. Reason is a short note for people, such
	// as the anomaly that caused it. It may be empty.
	Add(ctx context.Context, name, reason string, until time.Time) error
	// Remove stops protecting a name.
	Remove(ctx context.Context, name string) error
	// List returns every name that is protected now.
	List(ctx context.Context) ([]string, error)
}

// DefaultTable is the table Postgres uses when none is given.
const DefaultTable = "isowatch_protected"

// DB is the part of pgx that Postgres needs. *pgxpool.Pool and *pgx.Conn
// both work.
//
// Give it a plain pool, not one wrapped by IsoWatch, so the store's own
// queries are never tracked.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Postgres is a Store kept in a PostgreSQL table:
//
//	CREATE TABLE IF NOT EXISTS isowatch_protected (
//	  name       text PRIMARY KEY,
//	  reason     text NOT NULL DEFAULT '',
//	  added_at   timestamptz NOT NULL DEFAULT now(),
//	  expires_at timestamptz -- NULL: until removed
//	);
//
// A name whose expires_at has passed is not protected. The database's clock
// decides, so every replica agrees. A table made before expires_at existed
// gets the column the first time it is used, if the user owns the table.
// If not, it is used as before: names have no end.
//
// The user needs SELECT and INSERT on the table, and UPDATE to protect a
// name with an end or to make an ended protection endless. Without UPDATE,
// adding a name without an end still works.
//
// The IsoWatch collector can write to the same table, so a name it protects
// reaches every replica.
type Postgres struct {
	db    DB
	table string
	// noEnds is set when the table has no expires_at column and this user
	// may not add it (only the table's owner may). Then every name is
	// protected without an end, as before ends existed.
	noEnds atomic.Bool
}

// tablePart is one part of a table name. Only lower case plain identifiers
// are allowed, so the name means the same table whether a tool writes it
// with or without double quotes.
var tablePart = regexp.MustCompile(`^[a-z_][a-z0-9_$]{0,62}$`)

// NewPostgres returns a store that uses the given table, or DefaultTable if
// table is empty. The table may be schema qualified, like
// "isowatch.protected". It does not touch the database.
func NewPostgres(db DB, table string) (*Postgres, error) {
	if db == nil {
		return nil, errors.New("isowatch: protection store needs a database")
	}
	if table == "" {
		table = DefaultTable
	}
	if err := ValidTable(table); err != nil {
		return nil, err
	}
	return &Postgres{db: db, table: table}, nil
}

// ValidTable reports whether a table name can be used: one or two parts
// ("table" or "schema.table"), each a lower case identifier of letters,
// digits, "_" and "$", not starting with a digit, at most 63 characters.
func ValidTable(table string) error {
	parts := strings.Split(table, ".")
	if len(parts) > 2 {
		return fmt.Errorf("isowatch: protection table %q has too many parts", table)
	}
	for _, p := range parts {
		if !tablePart.MatchString(p) {
			return fmt.Errorf("isowatch: protection table %q must be a lower case name like %q or %q", table, DefaultTable, "isowatch."+DefaultTable)
		}
	}
	return nil
}

// Table returns the table name.
func (p *Postgres) Table() string { return p.table }

// CreateTableSQL returns the statement that creates the table.
func CreateTableSQL(table string) string {
	return `CREATE TABLE IF NOT EXISTS ` + table + ` (
  name       text PRIMARY KEY,
  reason     text NOT NULL DEFAULT '',
  added_at   timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz
)`
}

// CreateTable creates the table if it does not exist. Add also does this
// when it finds no table, so calling it is only needed when you want the
// table to exist before the first name is protected.
func (p *Postgres) CreateTable(ctx context.Context) error {
	if _, err := p.db.Exec(ctx, CreateTableSQL(p.table)); err != nil {
		return fmt.Errorf("isowatch: creating %s: %w", p.table, err)
	}
	return nil
}

// Add protects a name until the given time (zero: until Remove). If the
// table does not exist yet, it is created. A name that is protected already
// keeps the later end. A name whose protection ended is protected again,
// with the new reason.
func (p *Postgres) Add(ctx context.Context, name, reason string, until time.Time) error {
	if name == "" {
		return nil
	}
	var end any // NULL: no end
	if !until.IsZero() {
		end = until
	}
	upsert := func() error {
		_, err := p.db.Exec(ctx, `INSERT INTO `+p.table+` AS cur (name, reason, expires_at) VALUES ($1, $2, $3)
ON CONFLICT (name) DO UPDATE SET
  reason     = CASE WHEN cur.expires_at <= now() THEN excluded.reason ELSE cur.reason END,
  added_at   = CASE WHEN cur.expires_at <= now() THEN now() ELSE cur.added_at END,
  expires_at = CASE
    WHEN cur.expires_at <= now() THEN excluded.expires_at
    WHEN cur.expires_at IS NULL OR excluded.expires_at IS NULL THEN NULL
    ELSE greatest(cur.expires_at, excluded.expires_at) END`, name, reason, end)
		return err
	}
	// The statement of versions before ends: SELECT and INSERT are enough.
	plain := func() error {
		_, err := p.db.Exec(ctx, `INSERT INTO `+p.table+` (name, reason) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING`, name, reason)
		return err
	}
	var err error
	if p.noEnds.Load() {
		if !until.IsZero() {
			return fmt.Errorf("isowatch: protecting %q with an end: %s has no expires_at column, and only its owner can add it", name, p.table)
		}
		err = plain()
	} else {
		err = upsert()
		if undefinedTable(err) {
			if err := p.CreateTable(ctx); err != nil {
				return err
			}
			err = upsert()
		}
		if undefinedColumn(err) && p.addEnds(ctx) {
			err = upsert()
		}
		if err != nil && until.IsZero() && (undefinedColumn(err) || denied(err)) {
			err = plain()
		}
	}
	if err != nil {
		if !until.IsZero() && (denied(err) || undefinedColumn(err)) {
			return fmt.Errorf("isowatch: protecting %q with an end needs SELECT, INSERT and UPDATE on %s, and its expires_at column: %w", name, p.table, err)
		}
		return fmt.Errorf("isowatch: protecting %q in %s: %w", name, p.table, err)
	}
	return nil
}

// addEnds adds expires_at to a table made before it existed, and reports
// whether that worked. Only the table's owner may: for anyone else the
// table is used without ends from then on. Any other failure, like a
// timeout, is tried again next time.
func (p *Postgres) addEnds(ctx context.Context) bool {
	_, err := p.db.Exec(ctx, `ALTER TABLE `+p.table+` ADD COLUMN IF NOT EXISTS expires_at timestamptz`)
	if denied(err) {
		p.noEnds.Store(true)
	}
	return err == nil
}

// Remove stops protecting a name.
func (p *Postgres) Remove(ctx context.Context, name string) error {
	_, err := p.db.Exec(ctx, `DELETE FROM `+p.table+` WHERE name = $1`, name)
	if err != nil && !undefinedTable(err) {
		return fmt.Errorf("isowatch: unprotecting %q in %s: %w", name, p.table, err)
	}
	return nil
}

// List returns every name that is protected now: without an end, or with
// an end still ahead by the database's clock. A table that does not exist
// yet means that nothing is protected, so it returns no names and no error.
func (p *Postgres) List(ctx context.Context) ([]string, error) {
	names, err := p.list(ctx, !p.noEnds.Load())
	if undefinedColumn(err) {
		names, err = p.list(ctx, p.addEnds(ctx))
	}
	if err == nil {
		return names, nil
	}
	if undefinedTable(err) {
		return nil, nil
	}
	return nil, fmt.Errorf("isowatch: reading %s: %w", p.table, err)
}

// list reads the names; with ends, only those whose end has not passed.
func (p *Postgres) list(ctx context.Context, ends bool) ([]string, error) {
	q := `SELECT name FROM ` + p.table
	if ends {
		q += ` WHERE expires_at IS NULL OR expires_at > now()`
	}
	rows, err := p.db.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// undefinedColumn reports PostgreSQL error 42703 (no such column).
func undefinedColumn(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42703"
}

// denied reports PostgreSQL error 42501 (insufficient privilege).
func denied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// undefinedTable reports PostgreSQL error 42P01 (the table does not exist).
func undefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}
