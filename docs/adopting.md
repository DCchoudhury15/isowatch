# Add IsoWatch to a Go app

!!! abstract "In short"

    You tell IsoWatch which tables to watch and wrap your connection pool. Your queries stay
    as they are. Then a report shows which of your statements IsoWatch can follow, and which
    ones it cannot.

## Where it sits

```mermaid
flowchart TB
    H["Your handlers<br/>same SQL as before"]:::pg
    W["mon.Wrap(pool)<br/>adds hidden columns,<br/>takes them out again"]:::iw
    D[("PostgreSQL 18")]:::pg
    S["Sink<br/>gets a record of each<br/>committed transaction"]:::iw
    L["Check in the app,<br/>write to your log"]:::pg
    C["Send to the<br/>IsoWatch collector"]:::iw
    H --> W --> D
    W -.-> S
    S -->|one replica, staging| L
    S -->|production| C
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

You need PostgreSQL 18, Go 1.26 and a C compiler. [Install](install.md#what-you-need) says
why.

```bash
go get github.com/DCchoudhury15/isowatch/capture@latest
```

## 1. Pick the tables

You make one **monitor** when the app starts. It needs the tables to watch and a **sink**,
the place where the records go. This sink checks inside the app and writes each alert to
the log:

```go
sink := capture.NewCheckerSink(
    checker.Options{GroupBy: checker.ByTrace}, // step 2 says why
    func(a checker.Anomaly) {
        log.Printf("%s: %s\nfix: %s", a.Kind, a.Summary, a.Fix)
    })
```

Now name the tables you care about, or watch everything and leave some out. (With
`database/sql`, the pool argument is a little different. Step 2 shows it.)

=== "Name the tables"

    ```go
    mon, err := capture.New(ctx, pool, capture.Config{
        Tables: []string{"accounts", "orders"},
        Sink:   sink,
    })
    ```

=== "Watch everything"

    ```go
    mon, err := capture.New(ctx, pool, capture.Config{
        WatchAll:      true,
        ExcludeTables: []string{"audit.*", "sessions", "public.events"},
        Sink:          sink,
        Logger:        slog.Default(),
    })
    ```

    `ExcludeTables` takes `"schema.table"`, `"table"` (that name in any schema) or
    `"schema.*"` (a whole schema). It also removes tables that are listed in `Tables`.

!!! warning "Run your migrations first"

    The tables are read once, when `New` runs. A table created later is not watched until the
    app starts again.

A table can be watched when it is a plain table with a primary key. `WatchAll` skips tables
without a primary key and partitioned tables. That is not an error: `mon.SkippedTables()`
lists them with the reason, and `Logger` gets one line about them.

??? note "What else WatchAll leaves out"

    - The schemas `pg_catalog` and `information_schema`, temporary tables, and tables that
      belong to an extension.
    - The table of a [protection store](production.md#2-share-protection-across-replicas).
      Naming that table in `Tables` is an error.

Which sink to use:

| Sink | Where the check runs | Use it for |
|---|---|---|
| `capture.NewCheckerSink` | inside your app | staging, or a service with one replica |
| `capture.NewOTLPSink` | in the [collector](collector.md) | production, several replicas or services |
| `capture.NewOTelSink` | in the collector, sent through your app's own tracing | only when you do not sample traces. [Why](production.md#1-send-every-transaction-even-when-you-sample) |

## 2. Wrap the pool

=== "pgx"

    ```go
    db := mon.Wrap(pool)
    ```

    `db` has the same `Exec`, `Query`, `QueryRow`, `SendBatch`, `CopyFrom`, `Ping` and
    `Close` as the pool. The code that runs SQL does not change.

=== "database/sql"

    ```go
    cfg, err := pgx.ParseConfig(dsn)
    connector := stdlib.GetConnector(*cfg) // or: connector, err := pq.NewConnector(dsn)

    raw := sql.OpenDB(connector) // only for setup
    mon, err := capture.New(ctx, capture.SQLQuerier(raw), capture.Config{
        Tables: []string{"accounts"},
        Sink:   sink,
    })

    db := sql.OpenDB(mon.WrapConnector(connector))
    ```

    Use `db` in place of the `*sql.DB` you had.

=== "GORM"

    Make `db` as in the tab **database/sql**, then hand it to GORM:

    ```go
    gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{})
    ```

    Pass the request's context, so names and traces arrive: `gdb.WithContext(ctx)`.

=== "sqlx"

    Make `db` as in the tab **database/sql**, then hand it to sqlx:

    ```go
    xdb := sqlx.NewDb(db, "postgres")
    ```

    Use the `...Context` methods, so names and traces arrive: `xdb.GetContext(ctx, ...)`.

### One request, two statements

The most common lost update in web apps has no transaction at all:

```go
var balance int
db.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
db.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
```

PostgreSQL runs each statement as a transaction of its own. IsoWatch records it that way.
Each one alone is fine, so checking them one by one finds nothing.

**Check whole requests instead.** Set `GroupBy: checker.ByTrace` in the app, or
`group_by: trace` in the collector. All transactions with the same trace id then count as
one. Two such requests at the same time are reported as a lost update, and `LostWrites`
counts exactly the changes that were lost.

!!! note "Each request needs its own trace id"

    Normal HTTP tracing middleware, such as OpenTelemetry's, gives you one. A transaction
    without a trace id is checked on its own.

    One thing to know: a request that reads a row, and later changes it with
    `SET n = n + 1` in another transaction, is reported too, although no data was lost.

### What changes in your code with pgx

- Code that takes a `*pgxpool.Pool` needs its type changed. An interface with the methods
  above works as it is.
- `db.Begin` and `db.BeginTx` return a `*capture.Tx` instead of a `pgx.Tx`. It has the same
  `Exec`, `Query`, `QueryRow`, `Commit` and `Rollback`.
- `db.Do(ctx, opts, fn)` runs `fn` in a transaction and commits it. It also retries a
  [protected](concepts/protection.md) transaction.
- `db.Pool()` gives the plain pool back, for anything IsoWatch should not see.

You do not have to wrap the pool. `mon.Begin(ctx, pool, opts)` and `mon.Do(ctx, pool, opts, fn)`
start one tracked transaction on a plain pool.

### Or wrap a database/sql connector (GORM, sqlx, lib/pq)

This works with pgx's `stdlib` driver and with `lib/pq`, and so with the libraries on top of
them. IsoWatch follows the same things as with `Wrap`: statements in a transaction from
`db.BeginTx`, statements on their own, and prepared statements (`db.Prepare`, `tx.Stmt`).

- **Pass the context.** The name and the trace come from the context you give to `BeginTx`,
  `ExecContext` or `QueryContext`.
- **Start transactions with `db.BeginTx`.** If your code sends `BEGIN`, `COMMIT` or
  `ROLLBACK` as SQL text, it still works, but IsoWatch stops following that connection. The
  coverage report counts those statements with the reason
  "transaction control sent as SQL on this connection".
- **Retry protected transactions with `mon.DoSQL`.** A protected name starts at SERIALIZABLE
  in `db.BeginTx`, but only `DoSQL` also retries it when PostgreSQL rejects it:

```go
err := mon.DoSQL(capture.WithNameContext(ctx, "deposit"), db, nil, func(tx *sql.Tx) error {
    // read and write as usual
    return nil
})
```

??? note "Your code opens the database by driver name"

    Register the wrapped driver under a new name, and open that one:

    ```go
    sql.Register("postgres-isowatch", mon.WrapDriver(&stdlib.Driver{}))
    db, err := sql.Open("postgres-isowatch", dsn)
    ```

??? note "Sharing protection between replicas"

    `protection.NewPostgres` takes a pgx pool. An app that uses `database/sql` opens a small
    `pgxpool.Pool` just for that. See
    [Running in production](production.md#2-share-protection-across-replicas).

??? note "How this was tested"

    On PostgreSQL 18, with 16 workers doing read-then-write deposits at the same time. GORM on
    pgx's driver and sqlx on lib/pq each lost about 440 of 480 deposits, and IsoWatch counted
    exactly the same number every time.

[Add it to a GORM or sqlx app](recipes/gorm-sqlx.md) goes through one app from start to end.

## 3. Name what runs

A name such as `deposit` shows up in alerts, and it is what
[protection](concepts/protection.md) works on. Set it once per route, in your router or
middleware:

```go
func named(name string, h http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        h.ServeHTTP(w, r.WithContext(capture.WithNameContext(r.Context(), name)))
    })
}

mux.Handle("POST /deposit", named("deposit", depositHandler))
```

Every statement and transaction that runs with that context carries the name. To name one
transaction, pass `capture.WithName("deposit")` to `Begin` or `Do`. It wins over the context.

!!! tip "One name per kind of work"

    Use `deposit`, not `deposit-4711`. A name per request makes every alert look like a new
    bug.

## 4. Check what IsoWatch can see

IsoWatch adds its columns only to SQL it understands. Any other statement runs **unchanged**
and is **untracked**: a race that involves it can be missed. The coverage report shows how
many statements that is, and which ones:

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

How to read it:

- Only statements on watched tables count. `SELECT 1`, `SET` and statements on other tables
  are not in the percentage.
- Values are replaced by `$1`, `$2`, so the same query with other numbers is one line.
- `SendBatch` and `CopyFrom` cannot be followed yet. They are in the list so you can see them.

??? note "A count with a ~ in front"

    The list keeps at most 200 different statements. When it is full, a new statement takes the
    place of the least frequent one. So a frequent query that shows up late still gets in. Its
    count is then shown as `~N`, because it may be a little high.

### Get the report from a running app

| How | Code |
|---|---|
| **In your logs** | `Config{Logger: slog.Default(), ReportEvery: 10 * time.Minute}`. Call `mon.Close()` when the app stops |
| **On an internal HTTP port** | `mux.Handle("/debug/isowatch", mon.Handler())`. It answers in JSON. Add `?format=text` for the report above |
| **From code** | `mon.Coverage()` returns the numbers |

!!! warning "Do not put the report on a public port"

    It has no values from your data, but it does show your queries.

### What to do about untracked statements

Go through the lines of the report:

<div class="iw-steps" markdown>

1.  **Can this statement race?** A report query or an admin page usually does not matter.
    Leave it.

2.  **Can you write it in a way IsoWatch follows?** For example a plain
    `SELECT ... WHERE id = $1` instead of a `WITH` query. Or take a lock with `FOR UPDATE`,
    which makes the race impossible anyway.

3.  **If not, accept it.** The rest of the app is still checked.

</div>

[Limitations](limitations.md) has the full list of what IsoWatch follows.

## Checklist

- [ ] `Tables` or `WatchAll` is set, and you looked at `SkippedTables()`.
- [ ] The pool is wrapped with `mon.Wrap(pool)` or `mon.WrapConnector`, or transactions start
      with `mon.Do` and `mon.Begin`.
- [ ] Requests are checked by trace (`checker.ByTrace` or `group_by: trace`), if your app reads
      and writes in separate statements.
- [ ] Each route has a name, set with `WithNameContext`.
- [ ] You looked at the coverage report and decided on each untracked line.
- [ ] For production: you went through [Running in production](production.md).

## Where to go next

<div class="iw-next" markdown>
[Run it in production <span>Sampling, replicas, shared protection</span>](production.md)
[Test for races <span>Fail a test when two calls lose data</span>](testing.md)
[Watch first, then protect <span>A careful way to roll it out</span>](recipes/watch-then-protect.md)
[What IsoWatch adds to your SQL <span>The hidden columns, statement by statement</span>](concepts/row-versions.md)
</div>
