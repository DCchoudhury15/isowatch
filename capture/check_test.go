package capture

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DCchoudhury15/isowatch/checker"
	"github.com/DCchoudhury15/isowatch/history"
)

// checkThenBook books room 5 on day 7 the way many apps do: look for a
// booking, and insert one when there is none. With overlap, a and b both
// look before either inserts; without, b looks after a committed and finds
// its row. It returns how many bookings the room has.
func checkThenBook(t *testing.T, m *Monitor, pool *pgxpool.Pool, booking, check string, overlap bool) int {
	t.Helper()
	ctx := context.Background()
	look := func(tx *Tx) bool {
		var v any
		if err := tx.QueryRow(ctx, fmt.Sprintf(check, booking), 5, 7).Scan(&v); err != nil && err != pgx.ErrNoRows {
			t.Fatal(err)
		}
		switch x := v.(type) {
		case bool:
			return x
		case int32:
			return x > 0
		case int64:
			return x > 0
		case nil:
			return false
		}
		t.Fatalf("check returned %T", v)
		return false
	}
	insert := func(tx *Tx, id int) {
		var got int
		if err := tx.QueryRow(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, $3) RETURNING id", booking), id, 5, 7).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != id {
			t.Fatalf("RETURNING id gave %d, want %d", got, id)
		}
	}
	a, err := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("book"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Rollback(ctx) }()
	if look(a) {
		t.Fatal("a found a booking")
	}
	if !overlap {
		insert(a, 1)
		if err := a.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	b, err := m.Begin(ctx, pool, pgx.TxOptions{}, WithName("book"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Rollback(ctx) }()
	found := look(b)
	if overlap {
		insert(a, 1)
	}
	if !found {
		insert(b, 2)
	}
	if overlap {
		if err := a.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE room = 5 AND day = 7", booking)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A SELECT that finds no booking, then an INSERT: two at once both book
// the room. Each check missed the other's row, which only the INSERTs can
// show. One after the other, the second finds the first and books nothing,
// and nothing is reported. The check is a plain SELECT, an aggregate, or a
// SELECT with LIMIT 1 and FOR UPDATE (which locks nothing when nothing is
// there).
func TestDoubleBookingThroughCheckThenInsert(t *testing.T) {
	pool := testPool(t)
	for _, check := range []string{
		"SELECT id FROM %s WHERE room = $1 AND day = $2",
		"SELECT count(*) FROM %s WHERE room = $1 AND day = $2",
		"SELECT 1 FROM %s WHERE day = $2 AND room = $1 LIMIT 1 FOR UPDATE",
		"SELECT EXISTS (SELECT 1 FROM %s WHERE room = $1 AND day = $2)",
	} {
		t.Run(strings.Fields(check)[1], func(t *testing.T) {
			booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
			m, col := monitor(t, pool, booking)
			if n := checkThenBook(t, m, pool, booking, check, false); n != 1 {
				t.Fatalf("one after the other: %d bookings, want 1", n)
			}
			if got := col.all(); len(got) != 0 {
				t.Fatalf("one after the other: %+v", got)
			}
			if _, err := pool.Exec(context.Background(), "DELETE FROM "+booking); err != nil {
				t.Fatal(err)
			}
			if n := checkThenBook(t, m, pool, booking, check, true); n != 2 {
				t.Fatalf("the race did not happen: %d bookings", n)
			}
			got := col.all()
			if len(got) != 1 || got[0].Kind != checker.WriteSkew || !got[0].Phantom || got[0].Unexpected {
				t.Fatalf("want one write skew through a condition, got %+v", got)
			}
			t.Log(got[0].Summary)
			// Nothing was overwritten, so the fix is not about counting
			// again but about refusing the second row.
			if f := got[0].Fix; !strings.Contains(f, "a unique index (or an exclusion constraint)") || strings.Contains(f, "SET n = n + 1") {
				t.Fatalf("fix: %s", f)
			}
			if !strings.Contains(got[0].Summary, "or a check that finds nothing") {
				t.Fatalf("summary: %s", got[0].Summary)
			}
			if s := m.Stats(); s.Untracked != 0 {
				t.Fatalf("every statement should be tracked, stats %+v", s)
			}
		})
	}
}

// historyMonitor returns a Monitor that keeps every transaction it emits.
func historyMonitor(t *testing.T, pool *pgxpool.Pool, tables ...string) (*Monitor, func() []*history.Txn) {
	t.Helper()
	var mu sync.Mutex
	var got []*history.Txn
	m, err := New(context.Background(), pool, Config{Tables: tables, KeyMode: RawKeys,
		Sink: SinkFunc(func(_ context.Context, x *history.Txn) { mu.Lock(); got = append(got, x); mu.Unlock() })})
	if err != nil {
		t.Fatal(err)
	}
	return m, func() []*history.Txn {
		mu.Lock()
		defer mu.Unlock()
		return append([]*history.Txn(nil), got...)
	}
}

// What the INSERT records: the check's condition, at the check's
// statement, with the INSERT's snapshot; the rows the check returned as
// rows it read by that condition; and each new row that matches as its
// own. A new row that does not match records nothing, and the app sees
// exactly the rows and tags it would without IsoWatch.
func TestCheckThenInsertRecordsTheCheck(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	if _, err := pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (1, 5, 6)", booking)); err != nil {
		t.Fatal(err)
	}
	m, txns := historyMonitor(t, pool, booking)
	tx, err := m.Begin(ctx, pool, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, fmt.Sprintf("SELECT id FROM %s WHERE room = $1", booking), 5)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("check: %v %v", ids, err)
	}
	// Another room: no match.
	tag, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, $3)", booking), 2, 9, 7)
	if err != nil || tag.String() != "INSERT 0 1" {
		t.Fatalf("insert: %v %v", tag, err)
	}
	if n := len(tx.txn.Preds); n != 0 {
		t.Fatalf("a row of another room recorded %d conditions", n)
	}
	// Two rows of room 5 in one INSERT, and one of room 8.
	rows, err = tx.Query(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (3, 5, 7), (4, 8, 7), (5, 5, 8) RETURNING id, room", booking))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var id, room int
		if err := rows.Scan(&id, &room); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprint(id, room))
		if n := len(rows.FieldDescriptions()); n != 2 {
			t.Fatalf("%d columns", n)
		}
	}
	if rows.Err() != nil || strings.Join(got, ",") != "3 5,4 8,5 5" || rows.CommandTag().String() != "INSERT 0 3" {
		t.Fatalf("rows %v, tag %s, err %v", got, rows.CommandTag(), rows.Err())
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	all := txns()
	if len(all) != 1 {
		t.Fatalf("%d transactions", len(all))
	}
	x := all[0]
	if len(x.Preds) != 1 {
		t.Fatalf("conditions %+v", x.Preds)
	}
	pr := x.Preds[0]
	if pr.Stmt != 0 || x.Statements[pr.Q] != fmt.Sprintf("SELECT id FROM %s WHERE room = $1", booking) || pr.Snap == "" || pr.Table != "public."+booking {
		t.Fatalf("condition %+v, statements %q", pr, x.Statements)
	}
	if len(pr.Own) != 2 || pr.Own[0].Key != "3" || pr.Own[1].Key != "5" {
		t.Fatalf("own rows %+v, want 3 and 5", pr.Own)
	}
	if len(x.Reads) != 1 || x.Reads[0].Key != "1" || x.Reads[0].P != 1 {
		t.Fatalf("reads %+v, want row 1 read by the condition", x.Reads)
	}
	if len(x.Writes) != 4 {
		t.Fatalf("writes %+v", x.Writes)
	}
}

// Reads an INSERT cannot check record nothing more: the whole primary key
// (the INSERT would fail on it instead), a value the app may change in
// between (a pointer), a SELECT whose condition differs between sessions,
// and an INSERT into another table.
func TestChecksLeftOut(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	other := table(t, pool, "id int PRIMARY KEY, room int NOT NULL")
	m, txns := historyMonitor(t, pool, booking, other)
	room := 5
	for i, step := range []func(*Tx) error{
		func(tx *Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf("SELECT room FROM %s WHERE id = $1", booking), 10)
			return err
		},
		func(tx *Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf("SELECT id FROM %s WHERE room = $1", booking), &room)
			room = 6
			return err
		},
		func(tx *Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf("SELECT id FROM %s WHERE day > extract(day from now())", booking))
			return err
		},
		func(tx *Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf("SELECT id FROM %s WHERE room = $1", other), 6)
			return err
		},
	} {
		tx, err := m.Begin(ctx, pool, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := step(tx); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, 40)", booking), 10+i, room); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for i, x := range txns() {
		if len(x.Preds) != 0 {
			t.Errorf("transaction %d recorded %+v", i, x.Preds)
		}
	}
}

// The same race through database/sql.
func TestSQLDoubleBookingThroughCheckThenInsert(t *testing.T) {
	pool := testPool(t)
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	m, col := monitor(t, pool, booking)
	_, db := sqlDBs(t, m)
	ctx := context.Background()
	look := func(tx *sql.Tx) {
		var id int
		err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT id FROM %s WHERE room = $1 AND day = $2", booking), 5, 7).Scan(&id)
		if err != sql.ErrNoRows {
			t.Fatalf("found a booking: %v", err)
		}
	}
	insert := func(tx *sql.Tx, id int) {
		res, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, $3)", booking), id, 5, 7)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("rows affected %d, %v", n, err)
		}
	}
	a, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Rollback() }()
	b, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Rollback() }()
	look(a)
	look(b)
	insert(a, 1)
	insert(b, 2)
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(col.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := col.all()
	if len(got) != 1 || got[0].Kind != checker.WriteSkew || !got[0].Phantom {
		t.Fatalf("want one write skew through a condition, got %+v", got)
	}
}

// Under load: in each round 8 transactions book the same room at once,
// after a check. Every round where the room was booked twice must be
// reported (the bookers' transactions are named by round), and with an
// advisory lock taken first, nothing is booked twice and nothing is
// reported.
func TestCheckThenInsertUnderLoad(t *testing.T) {
	pool := testPool(t)
	for _, tc := range []struct {
		name, check string
		lock        bool
	}{
		{"select", "SELECT 1 FROM %s WHERE room = $1 AND day = 1 LIMIT 1", false},
		{"count", "SELECT count(*) FROM %s WHERE room = $1 AND day = 1", false},
		{"locked", "SELECT count(*) FROM %s WHERE room = $1 AND day = 1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			booking := table(t, pool, "id serial PRIMARY KEY, room int NOT NULL, day int NOT NULL")
			m, col := monitor(t, pool, booking)
			ctx := context.Background()
			const rounds, workers = 30, 8
			for r := 0; r < rounds; r++ {
				var wg sync.WaitGroup
				for w := 0; w < workers; w++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						err := m.Do(ctx, pool, pgx.TxOptions{}, func(tx *Tx) error {
							if tc.lock {
								if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", r); err != nil {
									return err
								}
							}
							var n int
							if err := tx.QueryRow(ctx, fmt.Sprintf(tc.check, booking), r).Scan(&n); err != nil && err != pgx.ErrNoRows {
								return err
							}
							if n > 0 {
								return nil
							}
							_, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (room, day) VALUES ($1, 1)", booking), r)
							return err
						}, WithName(fmt.Sprintf("book-%d", r)))
						if err != nil {
							t.Error(err)
						}
					}()
				}
				wg.Wait()
			}
			doubled := map[string]bool{}
			rows, err := pool.Query(ctx, fmt.Sprintf("SELECT room FROM %s GROUP BY room HAVING count(*) > 1", booking))
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var room int
				if err := rows.Scan(&room); err != nil {
					t.Fatal(err)
				}
				doubled[fmt.Sprintf("book-%d", room)] = true
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			reported := map[string]bool{}
			for _, a := range col.all() {
				for _, x := range a.Txns {
					reported[x.Name] = true
				}
			}
			for name := range reported {
				if !doubled[name] {
					t.Errorf("%s reported, but its room was booked once", name)
				}
			}
			t.Logf("rounds %d, booked twice %d, reported %d", rounds, len(doubled), len(reported))
			if tc.lock {
				if len(doubled) != 0 {
					t.Fatalf("booked twice with the lock: %v", doubled)
				}
				return
			}
			if len(doubled) == 0 {
				t.Skip("no round booked twice")
			}
			if len(reported) == 0 {
				t.Fatalf("%d rounds booked twice, none reported", len(doubled))
			}
		})
	}
}

// A row inserted in a savepoint that is then rolled back never existed for
// anyone else, so no check missed it: it is not kept as the check's own
// row, for a check followed by an insert or for NOT EXISTS.
func TestRolledBackInsertIsNotOwn(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	m, txns := historyMonitor(t, pool, booking)
	tx, err := m.Begin(ctx, pool, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	steps := []string{
		fmt.Sprintf("SELECT id FROM %s WHERE room = 5 AND day = 7", booking),
		fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (1, 5, 7)", booking), // kept
		"SAVEPOINT s",
		fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (2, 5, 7)", booking),
		fmt.Sprintf("INSERT INTO %s (id, room, day) SELECT 3, 6, 7 WHERE NOT EXISTS (SELECT 1 FROM %s WHERE room = 6 AND day = 7)", booking, booking),
		"ROLLBACK TO SAVEPOINT s",
		fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (4, 5, 7)", booking), // kept
	}
	for _, q := range steps {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	x := txns()[0]
	var own []string
	for _, p := range x.Preds {
		for _, o := range p.Own {
			own = append(own, o.Key)
		}
	}
	if strings.Join(own, ",") != "1,4" {
		t.Fatalf("own rows %v, want 1 and 4; conditions %+v", own, x.Preds)
	}
}

// A slice of values, as for room = ANY($1), is copied when the check
// runs: the app changing it before the insert changes nothing. A slice of
// pointers is not kept.
func TestCheckKeepsCopiesOfSlices(t *testing.T) {
	rooms := []int{5, 6}
	kept, ok := keepArgs(nil, []any{rooms, []string{"a"}, []byte("b"), 7})
	if !ok || len(kept) != 4 {
		t.Fatalf("kept %v, %v", kept, ok)
	}
	rooms[0] = 9
	if got := kept[0].([]int); got[0] != 5 {
		t.Fatalf("the copy changed: %v", got)
	}
	x := 1
	if _, ok := keepArgs(nil, []any{[]*int{&x}}); ok {
		t.Fatal("a slice of pointers was kept")
	}
	if _, ok := keepArgs(nil, []any{map[string]int{}}); ok {
		t.Fatal("a map was kept")
	}
	pool := testPool(t)
	ctx := context.Background()
	booking := table(t, pool, "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL")
	m, txns := historyMonitor(t, pool, booking)
	tx, err := m.Begin(ctx, pool, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rooms = []int{5, 6}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SELECT id FROM %s WHERE room = ANY($1) AND day = $2", booking), rooms, 7); err != nil {
		t.Fatal(err)
	}
	rooms[0] = 8 // a later change by the app
	if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (1, 5, 7), (2, 8, 7)", booking)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	x0 := txns()[0]
	if len(x0.Preds) != 1 || len(x0.Preds[0].Own) != 1 || x0.Preds[0].Own[0].Key != "1" {
		t.Fatalf("want room 5 matched by the check as it ran, got %+v", x0.Preds)
	}
}
