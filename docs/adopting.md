# Go apps

You choose which tables to watch, and you wrap your database pool. Your SQL stays the same.

You need PostgreSQL 18, Go 1.26 and a C compiler. If you use GORM or sqlx, there is a
[page for them](recipes/gorm-sqlx.md).

```bash
go get github.com/DCchoudhury15/isowatch/capture@latest
```

## 1. Choose the tables

Do this once, when your app starts. Create your tables first, because IsoWatch looks for them only at
the start.

```go
// Where alerts go. This one checks inside your app and writes to the log.
sink := capture.NewCheckerSink(
    checker.Options{GroupBy: checker.ByTrace},
    func(a checker.Anomaly) {
        log.Printf("%s: %s\nfix: %s", a.Kind, a.Summary, a.Fix)
    })

mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts", "orders"},
    Sink:   sink,
})
```

To watch all tables except a few:

```go
mon, err := capture.New(ctx, pool, capture.Config{
    WatchAll:      true,
    ExcludeTables: []string{"audit.*", "sessions"},
    Sink:          sink,
})
```

A table needs a primary key. `WatchAll` skips tables without one, and partitioned tables.
`mon.SkippedTables()` lists what it skipped.

If your app runs on several servers, send the records to a [collector](collector.md) instead. See
[Production setup](production.md).

## 2. Wrap the pool

=== "pgx"

    ```go
    db := mon.Wrap(pool)
    ```

    Use `db` where you used `pool`. It has the same methods, such as `Exec`, `Query` and `QueryRow`.

    If a function takes a `*pgxpool.Pool`, change its type to an interface with these methods. `db.Begin`
    gives you a `*capture.Tx`, which works like a `pgx.Tx`.

=== "database/sql"

    ```go
    cfg, err := pgx.ParseConfig(dsn)
    connector := stdlib.GetConnector(*cfg) // or: pq.NewConnector(dsn)

    raw := sql.OpenDB(connector) // only for the setup
    mon, err := capture.New(ctx, capture.SQLQuerier(raw), capture.Config{
        Tables: []string{"accounts"},
        Sink:   sink,
    })

    db := sql.OpenDB(mon.WrapConnector(connector))
    ```

    Use `db` where you used your old `*sql.DB`. Start transactions with `db.BeginTx`, not with `BEGIN` as
    SQL text. If you send `BEGIN` as text, IsoWatch stops following that connection.

??? note "Your code opens the database by driver name"

    ```go
    sql.Register("postgres-isowatch", mon.WrapDriver(&stdlib.Driver{}))
    db, err := sql.Open("postgres-isowatch", dsn)
    ```

### Requests without a transaction { #one-request-two-statements }

Many web apps read and save without a transaction:

```go
db.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
db.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
```

PostgreSQL sees two separate transactions here. Checked one by one, both look fine.

`GroupBy: checker.ByTrace` fixes this. It checks everything that belongs to one request together. For this,
each request needs its own **trace id**. Normal tracing middleware, such as OpenTelemetry, adds one. Without a
trace id, each transaction is checked alone.

!!! note

    With `ByTrace` you can get an alert although nothing was lost. This happens when a request reads a row and
    later changes it with `SET n = n + 1` in another transaction.

## 3. Give each kind of work a name

The name appears in alerts, and [protection](concepts/protection.md) needs it. Set it once per route:

```go
func named(name string, h http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        h.ServeHTTP(w, r.WithContext(capture.WithNameContext(r.Context(), name)))
    })
}

mux.Handle("POST /deposit", named("deposit", depositHandler))
```

Use one name per kind of work: `deposit`, not `deposit-4711`.

For one transaction only, use `capture.WithName("deposit")` with `mon.Do` or `mon.Begin`.

## 4. Check what IsoWatch can see

IsoWatch cannot follow every SQL statement. If it does not understand one, it runs it unchanged and does
not check it. The report tells you which ones:

```go
fmt.Print(mon.CoverageReport())
```

```text
isowatch: tracked 86% of statements on watched tables (80 of 92)
untracked: 10 GROUP BY with LIMIT, 1 WITH query, 1 batch (SendBatch)
top untracked statements:
    10  GROUP BY with LIMIT: SELECT owner, sum(balance) FROM accounts WHERE balance > $1 GROUP BY owner LIMIT $2
     1  WITH query: WITH rich AS (SELECT id FROM accounts WHERE balance > $1) SELECT count(*) FROM rich
     1  batch (SendBatch): UPDATE accounts SET balance = $1 WHERE id = $2
not watched: public.events (no primary key)
```

Look at each line in the list:

- **Is it only a report or an admin page?** Then leave it.
- **Can it cause lost data?** Then try to write it in a simpler way, or lock the row with `FOR UPDATE`.

[Which SQL it can follow](reference/sql.md) has the full list.

To get the report from a running app:

| Where | How |
|---|---|
| in your log | set `Logger: slog.Default()` and `ReportEvery: 10 * time.Minute` |
| on a private HTTP port | `mux.Handle("/debug/isowatch", mon.Handler())`. Add `?format=text` to read it as text |

The report shows your SQL, so do not put it on a public port.

## Before you go live

- [ ] The tables are set, and you looked at `mon.SkippedTables()`.
- [ ] The pool is wrapped.
- [ ] Each route has a name.
- [ ] You looked at the report.
- [ ] You read [Go live step by step](recipes/watch-then-protect.md).
