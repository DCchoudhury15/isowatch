package capture

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/DCchoudhury15/isowatch/checker"
	"github.com/DCchoudhury15/isowatch/history"
)

// sqlDBs opens the same database twice through pgx's database/sql driver:
// raw, and wrapped by m.
func sqlDBs(t *testing.T, m *Monitor) (raw, wrapped *sql.DB) {
	t.Helper()
	cfg, err := pgx.ParseConfig(testDSN())
	if err != nil {
		t.Fatal(err)
	}
	conn := stdlib.GetConnector(*cfg)
	raw = sql.OpenDB(conn)
	wrapped = sql.OpenDB(m.WrapConnector(conn))
	wrapped.SetMaxOpenConns(32)
	t.Cleanup(func() { _ = raw.Close(); _ = wrapped.Close() })
	return raw, wrapped
}

// txns collects every transaction a Monitor reports.
type txns struct {
	mu   sync.Mutex
	list []history.Txn
}

func (c *txns) Emit(_ context.Context, t *history.Txn) {
	c.mu.Lock()
	c.list = append(c.list, *t)
	c.mu.Unlock()
}

func (c *txns) all() []history.Txn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]history.Txn(nil), c.list...)
}

// The classic lost update, written with database/sql: read the balance in
// a transaction, write it back. IsoWatch must report it and count exactly
// the deposits the database lost.
func TestSQLTxLostUpdateCountsExactly(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	col := newCollected(t, checker.Options{})
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: col.sink, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)

	const workers, each = 16, 40
	var committed atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				rctx := WithNameContext(requestCtx(), "deposit")
				tx, err := db.BeginTx(rctx, nil)
				if err != nil {
					t.Error(err)
					return
				}
				var bal int
				if err := tx.QueryRowContext(rctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct), 1).Scan(&bal); err != nil {
					_ = tx.Rollback() // give the connection back, so a bug fails fast instead of hanging
					t.Error(err)
					return
				}
				if _, err := tx.ExecContext(rctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = $2", acct), bal+1, 1); err != nil {
					_ = tx.Rollback()
					t.Error(err)
					return
				}
				if err := tx.Commit(); err != nil {
					t.Error(err)
					return
				}
				committed.Add(1)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	var final int64
	if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)).Scan(&final); err != nil {
		t.Fatal(err)
	}
	lostInDB := committed.Load() - final
	lostSeen := int64(col.sink.Checker().LostWrites())
	got := col.all()
	t.Logf("committed=%d final=%d lost(db)=%d lost(isowatch)=%d anomalies=%v", committed.Load(), final, lostInDB, lostSeen, kinds(got))
	if lostInDB == 0 {
		t.Fatal("16 concurrent workers on one row should lose deposits; the test did not race")
	}
	if lostSeen != lostInDB {
		t.Fatalf("IsoWatch counted %d lost writes, the database lost %d", lostSeen, lostInDB)
	}
	if len(got) == 0 {
		t.Fatal("deposits were lost but no anomaly was reported")
	}
	for _, a := range got {
		if a.Kind != checker.LostUpdate || a.Unexpected {
			t.Fatalf("only expected lost updates are possible here, got %s: %s", a.Kind, a.Summary)
		}
		if len(a.Names()) != 1 || a.Names()[0] != "deposit" || len(a.TraceIDs()) < 2 {
			t.Fatalf("anomaly must name the requests: names %v traces %v", a.Names(), a.TraceIDs())
		}
	}
	if s := m.Stats(); s.Committed != committed.Load() || s.Tracked != 2*committed.Load() || s.Untracked != 0 {
		t.Fatalf("every transaction and statement should be tracked: %+v", s)
	}
}

// Read with one statement, write with another, both straight on the
// sql.DB (autocommit), each request in its own trace. Per request
// (checker.ByTrace) it is a lost update, counted exactly.
func TestSQLAutocommitReadThenWrite(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	byTrace := newCollected(t, checker.Options{GroupBy: checker.ByTrace})
	byTxn := newCollected(t, checker.Options{})
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: MultiSink{byTrace.sink, byTxn.sink}, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)

	const workers, each = 16, 40
	var committed atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				rctx := WithNameContext(requestCtx(), "deposit")
				var bal int
				if err := db.QueryRowContext(rctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct), 1).Scan(&bal); err != nil {
					t.Error(err)
					return
				}
				res, err := db.ExecContext(rctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = $2", acct), bal+1, 1)
				if err != nil {
					t.Error(err)
					return
				}
				if n, _ := res.RowsAffected(); n != 1 {
					t.Errorf("RowsAffected = %d, want 1", n)
					return
				}
				committed.Add(1)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	var final int64
	if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)).Scan(&final); err != nil {
		t.Fatal(err)
	}
	lostInDB := committed.Load() - final
	lostSeen := int64(byTrace.sink.Checker().LostWrites())
	t.Logf("committed=%d final=%d lost(db)=%d lost(isowatch)=%d", committed.Load(), final, lostInDB, lostSeen)
	if lostInDB == 0 {
		t.Fatal("the test did not race")
	}
	if lostSeen != lostInDB {
		t.Fatalf("IsoWatch counted %d lost writes, the database lost %d", lostSeen, lostInDB)
	}
	got := byTrace.all()
	if len(got) == 0 {
		t.Fatal("deposits were lost but no anomaly was reported")
	}
	for _, a := range got {
		if len(a.Names()) != 1 || a.Names()[0] != "deposit" || len(a.TraceIDs()) < 2 {
			t.Fatalf("anomaly must name the requests: names %v traces %v", a.Names(), a.TraceIDs())
		}
	}
	if n := len(byTxn.all()); n != 0 {
		t.Fatalf("one-statement transactions cannot form a cycle on one row, got %d anomalies", n)
	}
}

// The fixed version loses nothing and IsoWatch stays quiet, while still
// tracking every write.
func TestSQLRelativeUpdateStaysQuiet(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	col := newCollected(t, checker.Options{GroupBy: checker.ByTrace})
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: col.sink})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := db.ExecContext(requestCtx(), fmt.Sprintf("UPDATE %s SET balance = balance + 1 WHERE id = $1", acct), 1); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if got := col.all(); len(got) != 0 {
		t.Fatalf("relative updates cannot lose writes, got %v", kinds(got))
	}
	if s := m.Stats(); s.Tracked != 320 || s.Committed != 320 {
		t.Fatalf("every write should be tracked and reported: %+v", s)
	}
}

// What the app sees through the wrapped DB must be exactly what it sees
// without IsoWatch: columns, column types, values (NULLs included), rows
// affected, for tracked and untracked statements.
func TestSQLResultsMatchRaw(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, owner text, balance numeric(10,2), note text, data bytea")
	other := table(t, pool, "id int PRIMARY KEY, v text")
	if _, err := pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %s SELECT g, 'owner '||g, g*1.5, CASE WHEN g %% 3 = 0 THEN NULL ELSE 'n'||g END, '\x00ff'::bytea FROM generate_series(1, 300) g`, acct)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 'x')", other)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink})
	if err != nil {
		t.Fatal(err)
	}
	raw, db := sqlDBs(t, m)

	type result struct {
		Cols  []string
		Types []string
		Rows  [][]any
	}
	read := func(d *sql.DB, q string, args ...any) result {
		t.Helper()
		rows, err := d.QueryContext(ctx, q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var r result
		r.Cols, _ = rows.Columns()
		cts, _ := rows.ColumnTypes()
		for _, ct := range cts {
			n, _ := ct.Nullable()
			p, s, _ := ct.DecimalSize()
			r.Types = append(r.Types, fmt.Sprintf("%s %v %v %d %d", ct.DatabaseTypeName(), ct.ScanType(), n, p, s))
		}
		for rows.Next() {
			vals := make([]any, len(r.Cols))
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			r.Rows = append(r.Rows, vals)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return r
	}
	queries := []struct {
		q    string
		args []any
	}{
		{fmt.Sprintf("SELECT * FROM %s ORDER BY id", acct), nil},
		{fmt.Sprintf("SELECT owner, note FROM %s WHERE id <= $1 ORDER BY id", acct), []any{50}},
		{fmt.Sprintf("SELECT count(*) FROM %s WHERE balance > $1", acct), []any{10}},
		{fmt.Sprintf("SELECT a.id, o.v FROM %s a LEFT JOIN %s o ON o.id = a.id WHERE a.id < 5 ORDER BY a.id", acct, other), nil},
		{fmt.Sprintf("SELECT * FROM %s", other), nil},
		{fmt.Sprintf("SELECT * FROM %s WHERE id = -1", acct), nil},
		// A Go slice works as an argument only because pgx's driver
		// accepts it (CheckNamedValue); database/sql's default would not.
		{fmt.Sprintf("SELECT id, owner FROM %s WHERE id = ANY($1) ORDER BY id", acct), []any{[]int32{3, 5, 8}}},
	}
	for _, q := range queries {
		want, got := read(raw, q.q, q.args...), read(db, q.q, q.args...)
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("%s:\nraw     %+v\nwrapped %+v", q.q, want.Cols, got.Cols)
		}
	}
	// Writes: RETURNING rows and rows affected match (run each twice:
	// raw, then wrapped, on separate rows so both change something).
	ret := func(d *sql.DB, id int) result {
		return read(d, fmt.Sprintf("UPDATE %s SET note = 'w' WHERE id = $1 RETURNING id, note, balance", acct), id)
	}
	if w, g := ret(raw, 10), ret(db, 11); len(w.Rows) != 1 || len(g.Rows) != 1 || !reflect.DeepEqual(w.Cols, g.Cols) || !reflect.DeepEqual(w.Types, g.Types) {
		t.Fatalf("RETURNING differs:\nraw     %+v\nwrapped %+v", w, g)
	}
	affected := func(d *sql.DB, lo, hi int) int64 {
		res, err := d.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET note = 'e' WHERE id BETWEEN $1 AND $2", acct), lo, hi)
		if err != nil {
			t.Fatal(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if w, g := affected(raw, 100, 119), affected(db, 200, 219); w != 20 || g != 20 {
		t.Fatalf("rows affected: raw %d, wrapped %d, want 20", w, g)
	}
	// A write that matches nothing returns no rows, and the Exec of a
	// write without RETURNING shows no rows either.
	if g := read(db, fmt.Sprintf("UPDATE %s SET note = 'z' WHERE id BETWEEN 1 AND 3", acct)); len(g.Rows) != 0 || len(g.Cols) != 0 {
		t.Fatalf("a write without RETURNING must return no rows and no columns, got %v %v", g.Cols, g.Rows)
	}
	if s := m.Stats(); s.Tracked == 0 {
		t.Fatalf("the statements on %s should be tracked: %+v", acct, s)
	}
	for _, x := range sink.all() {
		for _, w := range x.Writes {
			if w.OldXmin == 0 || w.NewXmin == 0 {
				t.Fatalf("write without versions: %+v", w)
			}
		}
	}
}

// Statements prepared with db.Prepare are tracked like the others.
func TestSQLPreparedStatements(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 10), (2, 20)", acct)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)
	sel, err := db.PrepareContext(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct))
	if err != nil {
		t.Fatal(err)
	}
	defer sel.Close()
	upd, err := db.PrepareContext(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = $2", acct))
	if err != nil {
		t.Fatal(err)
	}
	defer upd.Close()

	tx, err := db.BeginTx(WithNameContext(ctx, "move"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit; frees the connection if the test fails
	var b int
	if err := tx.StmtContext(ctx, sel).QueryRowContext(ctx, 2).Scan(&b); err != nil || b != 20 {
		t.Fatalf("scan %d %v", b, err)
	}
	res, err := tx.StmtContext(ctx, upd).ExecContext(ctx, b+1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("RowsAffected = %d", n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := sink.all()
	if len(got) != 1 || got[0].Name != "move" || len(got[0].Reads) != 1 || got[0].Reads[0].Key != "2" ||
		len(got[0].Writes) != 1 || got[0].Writes[0].OldKey != "2" || got[0].Writes[0].OldXmin != got[0].Reads[0].Xmin {
		t.Fatalf("want one txn reading and writing row 2 (the version it read), got %+v", got)
	}
	// A prepared statement takes pgx argument types too.
	many, err := db.PrepareContext(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE id = ANY($1)", acct))
	if err != nil {
		t.Fatal(err)
	}
	defer many.Close()
	var n int
	if err := many.QueryRowContext(ctx, []int32{1, 2}).Scan(&n); err != nil || n != 2 {
		t.Fatalf("count %d %v", n, err)
	}
	// And outside a transaction, each run is its own transaction.
	if _, err := upd.ExecContext(ctx, 5, 1); err != nil {
		t.Fatal(err)
	}
	if got := sink.all(); len(got) != 3 || len(got[2].Writes) != 1 || got[2].Writes[0].OldKey != "1" {
		t.Fatalf("prepared autocommit write not reported: %+v", got)
	}
}

// A rolled back transaction, and a failed one, report nothing.
func TestSQLRollbackAndErrorsReportNothing(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int CHECK (balance >= 0)")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 10)", acct)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)
	upd := fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct)

	tx, _ := db.BeginTx(ctx, nil)
	if _, err := tx.ExecContext(ctx, upd, 5); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()

	// The second statement fails, so COMMIT ends in a rollback.
	tx, _ = db.BeginTx(ctx, nil)
	if _, err := tx.ExecContext(ctx, upd, 6); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, upd, -1); err == nil {
		t.Fatal("the CHECK constraint should fail")
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("commit of a failed transaction should fail")
	}

	// An autocommit statement that fails.
	if _, err := db.ExecContext(ctx, upd, -1); err == nil {
		t.Fatal("the CHECK constraint should fail")
	}
	if got := sink.all(); len(got) != 0 {
		t.Fatalf("nothing committed, but IsoWatch reported %+v", got)
	}
	// On one connection: right after a rollback, the next statement is its
	// own transaction again, and is reported.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err = conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, upd, 8); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if _, err := conn.ExecContext(ctx, upd, 9); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if got := sink.all(); len(got) != 1 || len(got[0].Writes) != 1 {
		t.Fatalf("the write after the rollback must be reported on its own, got %+v", got)
	}

	// A read that fails half way through its rows (division by zero at
	// id 150) did not commit, so the rows it read before the error must
	// not be reported.
	big := table(t, pool, "id int PRIMARY KEY")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s SELECT generate_series(1, 300)", big)); err != nil {
		t.Fatal(err)
	}
	m2, err := New(ctx, pool, Config{Tables: []string{big}, Sink: sink})
	if err != nil {
		t.Fatal(err)
	}
	_, db2 := sqlDBs(t, m2)
	rows, err := db2.QueryContext(ctx, fmt.Sprintf("SELECT id, 1 / (id - 150) FROM %s ORDER BY id", big))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if rows.Err() == nil || n == 0 {
		t.Fatalf("want some rows then a division by zero, got %d rows, err %v", n, rows.Err())
	}
	_ = rows.Close()
	if got := sink.all(); len(got) != 1 {
		t.Fatalf("the failed read must not be reported, got %d transactions", len(got))
	}

	// After all that, every connection is outside a transaction again: an
	// autocommit write is reported on its own.
	for i := 0; i < 3; i++ {
		if _, err := db.ExecContext(ctx, upd, 7); err != nil {
			t.Fatal(err)
		}
	}
	if got := sink.all(); len(got) != 4 {
		t.Fatalf("want 3 more one-statement transactions after the rollbacks, got %d in all", len(got))
	}
}

// ROLLBACK TO SAVEPOINT undoes writes, so IsoWatch must forget them, with
// Exec and with Query.
func TestSQLSavepoints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0), (2, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)
	for _, useQuery := range []bool{false, true} {
		run := func(tx *sql.Tx, q string) {
			t.Helper()
			if useQuery {
				rows, err := tx.QueryContext(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				for rows.Next() {
				}
				if err := rows.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if _, err := tx.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		run(tx, fmt.Sprintf("UPDATE %s SET balance = balance + 1 WHERE id = 1", acct))
		run(tx, "SAVEPOINT a")
		run(tx, fmt.Sprintf("UPDATE %s SET balance = balance + 1 WHERE id = 2", acct))
		run(tx, "ROLLBACK TO SAVEPOINT a")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	got := sink.all()
	if len(got) != 2 {
		t.Fatalf("want 2 transactions, got %d", len(got))
	}
	for i, x := range got {
		if len(x.Writes) != 1 || x.Writes[0].NewKey != "1" {
			t.Fatalf("txn %d: the write to row 2 was rolled back and must be forgotten: %+v", i, x.Writes)
		}
	}
}

// BEGIN sent as SQL on a pinned connection: IsoWatch cannot follow the
// transaction, so it stops tracking that connection instead of guessing.
func TestSQLTxControlAsSQLStopsTracking(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, q := range []string{"BEGIN", fmt.Sprintf("UPDATE %s SET balance = 1 WHERE id = 1", acct), "ROLLBACK",
		fmt.Sprintf("UPDATE %s SET balance = 2 WHERE id = 1", acct)} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var bal int
	if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)).Scan(&bal); err != nil || bal != 2 {
		t.Fatalf("balance %d %v: queries must still work", bal, err)
	}
	if got := sink.all(); len(got) != 0 {
		t.Fatalf("the rolled back write must not be reported, got %+v", got)
	}
	if c := m.Coverage(); c.Tracked != 0 || c.Reasons["transaction control sent as SQL on this connection"] == 0 {
		t.Fatalf("statements on that connection should be untracked with a reason: %+v", c)
	}
}

// The isolation level asked for in BeginTx is the one recorded; a protected
// name runs at SERIALIZABLE.
func TestSQLIsolationAndProtection(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink})
	if err != nil {
		t.Fatal(err)
	}
	_, db := sqlDBs(t, m)
	read := fmt.Sprintf("SELECT balance FROM %s WHERE id = 1", acct)
	level := func(c context.Context, opts *sql.TxOptions) string {
		var lvl string
		var b int
		err := m.DoSQL(c, db, opts, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(c, read).Scan(&b); err != nil {
				return err
			}
			return tx.QueryRowContext(c, "SELECT current_setting('transaction_isolation')").Scan(&lvl)
		})
		if err != nil {
			t.Fatal(err)
		}
		return lvl
	}
	if got := level(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}); got != "repeatable read" {
		t.Fatalf("level %q", got)
	}
	if got := level(ctx, nil); got != "read committed" {
		t.Fatalf("level %q", got)
	}
	m.Protect("deposit")
	if got := level(WithNameContext(ctx, "deposit"), nil); got != "serializable" {
		t.Fatalf("a protected transaction must run at serializable, ran at %q", got)
	}
	// After SET TRANSACTION inside the transaction, IsoWatch no longer
	// knows the level for sure, so it records it as unknown.
	if err := m.DoSQL(ctx, db, nil, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
			return err
		}
		var b int
		return tx.QueryRowContext(ctx, read).Scan(&b)
	}); err != nil {
		t.Fatal(err)
	}
	got := sink.all()
	want := []string{"repeatable read", "read committed", "serializable", ""}
	if len(got) != 4 {
		t.Fatalf("want 4 transactions, got %d", len(got))
	}
	for i, x := range got {
		if x.Isolation != want[i] {
			t.Fatalf("txn %d recorded isolation %q, want %q", i, x.Isolation, want[i])
		}
	}

	// Protected and retried: the racing deposits lose nothing.
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				c := WithNameContext(ctx, "deposit")
				err := m.DoSQL(c, db, nil, func(tx *sql.Tx) error {
					var b int
					if err := tx.QueryRowContext(c, read).Scan(&b); err != nil {
						return err
					}
					_, err := tx.ExecContext(c, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct), b+1)
					return err
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	var final int
	if err := pool.QueryRow(ctx, read).Scan(&final); err != nil || final != 80 {
		t.Fatalf("protected deposits: balance %d (want 80), %v", final, err)
	}
}

// New works through database/sql too, including composite keys with names
// that need quoting.
func TestSQLQuerierSetup(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	tbl := table(t, pool, `"Region" text, "two words" int, v int, PRIMARY KEY ("Region", "two words")`)
	cfg, _ := pgx.ParseConfig(testDSN())
	raw := sql.OpenDB(stdlib.GetConnector(*cfg))
	defer raw.Close()
	sink := &txns{}
	m, err := New(ctx, SQLQuerier(raw), Config{Tables: []string{tbl}, Sink: sink, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(ctx, SQLQuerier(raw), Config{Tables: []string{"iw_does_not_exist"}, Sink: sink}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("a missing table must say so, got %v", err)
	}
	db := sql.OpenDB(m.WrapConnector(stdlib.GetConnector(*cfg)))
	defer db.Close()
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s VALUES ('eu', 1, 0)`, tbl)); err != nil {
		t.Fatal(err)
	}
	if got := sink.all(); len(got) != 1 || len(got[0].Writes) != 1 || got[0].Writes[0].NewKey != "eu|1" {
		t.Fatalf("composite key not read right: %+v", got)
	}
}

func TestParseTextArray(t *testing.T) {
	good := map[string][]string{
		`{}`:                  nil,
		`{id}`:                {"id"},
		`{a,b}`:               {"a", "b"},
		`{"two words",x}`:     {"two words", "x"},
		`{"a,b","q\"t","\\"}`: {"a,b", `q"t`, `\`},
	}
	for in, want := range good {
		got, err := parseTextArray(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{``, `id`, `{a`, `{"a}`, `{a,}`, `{NULL}`, `{"a"b}`, `{a,,b}`} {
		if got, err := parseTextArray(in); err == nil {
			t.Errorf("%s: want an error, got %q", in, got)
		}
	}
}

// A driver without QueryerContext still works: database/sql prepares each
// statement, and the prepared statement is tracked.
func TestSQLDriverWithoutQueryer(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	acct := table(t, pool, "id int PRIMARY KEY, balance int")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 0)", acct)); err != nil {
		t.Fatal(err)
	}
	sink := &txns{}
	m, err := New(ctx, pool, Config{Tables: []string{acct}, Sink: sink, KeyMode: RawKeys})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := pgx.ParseConfig(testDSN())
	db := sql.OpenDB(m.WrapConnector(prepareOnly{stdlib.GetConnector(*cfg)}))
	defer db.Close()
	var b int
	if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT balance FROM %s WHERE id = $1", acct), 1).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET balance = $1 WHERE id = 1", acct), b+1); err != nil {
		t.Fatal(err)
	}
	got := sink.all()
	if len(got) != 2 || len(got[0].Reads) != 1 || len(got[1].Writes) != 1 {
		t.Fatalf("both statements should be tracked through Prepare: %+v", got)
	}
}

// prepareOnly hides every optional interface of the connections it makes,
// like an old driver.
type prepareOnly struct{ c driver.Connector }

func (p prepareOnly) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := p.c.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return plainConn{c}, nil
}
func (p prepareOnly) Driver() driver.Driver { return p.c.Driver() }

type plainConn struct{ c driver.Conn }

func (c plainConn) Prepare(q string) (driver.Stmt, error) { return c.c.Prepare(q) }
func (c plainConn) Close() error                          { return c.c.Close() }
func (c plainConn) Begin() (driver.Tx, error) {
	return c.c.(driver.ConnBeginTx).BeginTx(context.Background(), driver.TxOptions{})
}

// The Gitea stale count through database/sql, as plain statements and as
// prepared ones: the parameter values reach the condition names, so both
// counts name the same condition and the race is found.
func TestSQLStaleCount(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepared=%v", prepared), func(t *testing.T) {
			pool := testPool(t)
			issue, comment := countTables(t, pool)
			m, col := monitor(t, pool, issue, comment)
			_, db := sqlDBs(t, m)
			ctx := context.Background()
			add := fmt.Sprintf("INSERT INTO %s (issue_id, body) VALUES ($1, 'hi')", comment)
			recount := fmt.Sprintf("UPDATE %s SET num_comments = (SELECT count(*) FROM %s WHERE issue_id = $1) WHERE id = $1", issue, comment)
			exec := func(tx *sql.Tx, q string) error {
				if !prepared {
					_, err := tx.ExecContext(ctx, q, int64(1))
					return err
				}
				st, err := tx.PrepareContext(ctx, q)
				if err != nil {
					return err
				}
				defer st.Close()
				_, err = st.ExecContext(ctx, int64(1))
				return err
			}
			a, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, tx := range []*sql.Tx{a, b} {
				if err := exec(tx, add); err != nil {
					t.Fatal(err)
				}
			}
			if err := exec(a, recount); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- exec(b, recount) }()
			waitForLockWait(t, pool, issue)
			if err := a.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := b.Commit(); err != nil {
				t.Fatal(err)
			}
			got := col.all()
			if len(got) != 1 || got[0].Kind != checker.GSingle || !got[0].Phantom {
				t.Fatalf("want one stale count, got %+v", got)
			}
		})
	}
}
