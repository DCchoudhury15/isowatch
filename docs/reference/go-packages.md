# Go packages

Most apps need two packages: `capture` and `checker`. Tests also need `isowatchtest`.

| Package | What it is for |
|---|---|
| [capture](#capture) | record what your app reads and saves |
| [checker](#checker) | the settings of the check, and the alert |
| [isowatchtest](#isowatchtest) | make a test fail when data is lost |
| [protection](#protection) | share protected names between servers |
| [proxy](#proxy) | run the proxy inside your own program |
| [history](#history) | read the records |
| [rewrite](#rewrite) | see what IsoWatch adds to your SQL |
| [isowatchprocessor](#isowatchprocessor) | build your own collector |

Every import path starts with `github.com/DCchoudhury15/isowatch/`. All need Go 1.26. All except `checker`, `history` and `protection` also need a C
compiler.

This page shows the parts you use most. The links lead to the full list.

## capture

Records what each transaction reads and saves. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/capture)

| Name | What it does |
|---|---|
| `New(ctx, db, Config)` | starts IsoWatch. [Settings](configuration.md#the-library) |
| `Monitor.Wrap(pool)` | wraps a pgx pool |
| `Monitor.WrapConnector(c)` | the same for `database/sql`, GORM and sqlx |
| `Monitor.Do(ctx, db, opts, fn, ...)` | runs a transaction, and repeats it if it is protected |
| `Monitor.DoSQL(...)` | the same for `database/sql` |
| `NewCheckerSink(opts, fn)` | checks in your app |
| `NewOTLPSink(ctx, opts)` | sends everything to a collector |

??? note "A full example"

    ```go
    package main

    import (
        "context"
        "log"
        "os"

        "github.com/jackc/pgx/v5"
        "github.com/jackc/pgx/v5/pgxpool"

        "github.com/DCchoudhury15/isowatch/capture"
        "github.com/DCchoudhury15/isowatch/checker"
    )

    func main() {
        ctx := context.Background()
        pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
        if err != nil {
            log.Fatal(err)
        }
        defer pool.Close()

        sink := capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
            log.Println("ANOMALY", a.Kind, a.Summary)
        })
        mon, err := capture.New(ctx, pool, capture.Config{
            Tables: []string{"accounts"},
            Sink:   sink,
        })
        if err != nil {
            log.Fatal(err)
        }
        defer mon.Close()

        err = mon.Do(ctx, pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
            _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + 50 WHERE id = 1")
            return err
        }, capture.WithName("deposit"))
        if err != nil {
            log.Fatal(err)
        }
        log.Print(mon.CoverageReport())
    }
    ```

## checker

Compares the records and finds the problems. It needs no database. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/checker)

| Name | What it does |
|---|---|
| `Options` | the [settings](configuration.md#the-checker) |
| `Anomaly` | one alert: `Kind`, `Summary`, `Steps`, `Fix`, `Names()`, `TraceIDs()` |
| `LostUpdate`, `WriteSkew`, `GSingle`, `G2Item`, `G2`, `G1c`, `G0` | the [kinds](../concepts/anomalies.md#the-kinds) |
| `New(Options)` | makes a checker of your own |
| `Checker.Add(txn)` | adds one transaction and returns new alerts |
| `Checker.LostWrites()` | how many writes were lost so far |

??? note "A full example: the lost update from How it works"

    ```go
    package main

    import (
        "fmt"
        "time"

        "github.com/DCchoudhury15/isowatch/checker"
        "github.com/DCchoudhury15/isowatch/history"
    )

    func main() {
        const row = "public.accounts"
        c := checker.New(checker.Options{})
        c.Add(&history.Txn{ID: "a", Name: "deposit", Commit: time.Now(),
            Reads:  []history.Read{{Table: row, Key: "1", Xmin: 760}},
            Writes: []history.Write{{Table: row, OldKey: "1", OldXmin: 760, NewKey: "1", NewXmin: 761, Stmt: 1}},
        })
        found := c.Add(&history.Txn{ID: "b", Name: "deposit", Commit: time.Now(),
            Reads:  []history.Read{{Table: row, Key: "1", Xmin: 760}},
            Writes: []history.Write{{Table: row, OldKey: "1", OldXmin: 761, NewKey: "1", NewXmin: 762, Stmt: 1}},
        })
        for _, a := range found {
            fmt.Println(a.Kind, a.Summary)
        }
    }
    ```

    ```text
    lost-update Lost update on public.accounts(1): a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.
    ```

## isowatchtest

Makes `go test` fail when data is lost. [Go tests](../testing.md) is the guide. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/isowatchtest)

| Name | What it does |
|---|---|
| `New(t, pool, options...)` | starts IsoWatch for one test. [Options](configuration.md#tests) |
| `Concurrently(t, n, fn)` | runs `fn` n times at the same moment |
| `Repeat(rounds)` | does that several times |
| `Monitor.ExpectNoAnomalies()` | fails now if there was a problem, or if nothing was checked |
| `Monitor.ExpectAnomaly(kind)` | passes only if this problem happened |
| `NewTrace(ctx)` | gives one call its own trace id |

## protection

Keeps the list of protected names in a table, so all servers can read it. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/protection)

| Name | What it does |
|---|---|
| `NewPostgres(db, table)` | uses this table. An empty name means `isowatch_protected` |
| `Postgres.CreateTable(ctx)` | creates the table |
| `Postgres.Add(ctx, name, reason, until)` | protects a name. A zero time means no end |
| `Postgres.Remove(ctx, name)` | removes a name |
| `Postgres.List(ctx)` | lists the names |
| `CreateTableSQL(table)` | gives you the SQL for the table |
| `Store` | the interface, if you want to keep the list somewhere else |

??? note "A full example"

    ```go
    package main

    import (
        "context"
        "fmt"
        "log"
        "os"
        "time"

        "github.com/jackc/pgx/v5/pgxpool"

        "github.com/DCchoudhury15/isowatch/protection"
    )

    func main() {
        ctx := context.Background()
        pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
        if err != nil {
            log.Fatal(err)
        }
        defer pool.Close()

        store, err := protection.NewPostgres(pool, "") // the table isowatch_protected
        if err != nil {
            log.Fatal(err)
        }
        if err := store.CreateTable(ctx); err != nil {
            log.Fatal(err)
        }
        if err := store.Add(ctx, "deposit", "raced in a test", time.Now().Add(24*time.Hour)); err != nil {
            log.Fatal(err)
        }
        names, err := store.List(ctx)
        fmt.Println(names, err)
    }
    ```

    ```text
    [deposit] <nil>
    ```

## proxy

The proxy as a Go package. Most people use the [program](cli.md#the-proxy). [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/proxy)

| Name | What it does |
|---|---|
| `Config` | the settings. `Upstream` and `Monitor` are required |
| `New(Config)` | makes a proxy |
| `Proxy.Serve(listener)` | accepts connections |
| `Proxy.Shutdown(ctx)` | waits for open connections, then stops |
| `Proxy.Stats()` | the numbers |
| `LoadKeyPair(cert, key)` | loads a certificate, and again when the file changes |

??? note "A full example"

    ```go
    package main

    import (
        "context"
        "log"
        "log/slog"
        "net"
        "os"

        "github.com/jackc/pgx/v5/pgxpool"

        "github.com/DCchoudhury15/isowatch/capture"
        "github.com/DCchoudhury15/isowatch/checker"
        "github.com/DCchoudhury15/isowatch/proxy"
    )

    func main() {
        ctx := context.Background()
        pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
        if err != nil {
            log.Fatal(err)
        }
        mon, err := capture.New(ctx, pool, capture.Config{
            Tables: []string{"accounts"},
            Sink: capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
                log.Println("ANOMALY", a.Kind, a.Summary)
            }),
        })
        if err != nil {
            log.Fatal(err)
        }
        p, err := proxy.New(proxy.Config{Upstream: "localhost:5432", Monitor: mon, Logger: slog.Default()})
        if err != nil {
            log.Fatal(err)
        }
        ln, err := net.Listen("tcp", "localhost:6432")
        if err != nil {
            log.Fatal(err)
        }
        log.Fatal(p.Serve(ln))
    }
    ```

## history

The record of one transaction. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/history)

| Name | What it does |
|---|---|
| `Txn` | one transaction: its name, isolation level, reads, writes and SQL |
| `Read`, `Write`, `Version` | one row that was read or saved, and one version of a row |
| `EncodeHistory(txn)`, `DecodeHistory(text, txn)` | writes and reads the field [`isowatch.txn.history`](spans-and-metrics.md#isowatchtxn) |

??? note "A full example"

    ```go
    package main

    import (
        "fmt"
        "log"

        "github.com/DCchoudhury15/isowatch/history"
    )

    func main() {
        // The text of the span attribute isowatch.txn.history.
        text := `{"r":[{"t":"public.accounts","k":"1","x":760,"s":0,"q":0}],"q":["SELECT balance FROM accounts WHERE id = $1"]}`
        var txn history.Txn
        if err := history.DecodeHistory(text, &txn); err != nil {
            log.Fatal(err)
        }
        for _, r := range txn.Reads {
            fmt.Println("read", r.Version())
        }
    }
    ```

    ```text
    read public.accounts 1 760
    ```

## rewrite

Adds the extra columns to your SQL. The import path is `capture/rewrite`. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/capture/rewrite)

| Name | What it does |
|---|---|
| `Make(sql, catalog)` | plans one statement |
| `Plan` | the new SQL, the number of extra columns, and `Reason` if nothing was changed |
| `Catalog` | tells it which tables are watched, and their primary keys |
| `Normalize(sql)` | the SQL without its values |

??? note "A full example"

    ```go
    package main

    import (
        "fmt"

        "github.com/DCchoudhury15/isowatch/capture/rewrite"
    )

    type catalog struct{}

    func (catalog) Lookup(schema, name string) (*rewrite.Table, bool) {
        if name != "accounts" {
            return nil, false
        }
        return &rewrite.Table{Schema: "public", Name: "accounts", PK: []string{"id"}, Unqualified: true}, true
    }

    func main() {
        p := rewrite.Make("UPDATE accounts SET balance = $1 WHERE id = $2", catalog{})
        fmt.Println(p.SQL)
        fmt.Println(p.Hidden)
    }
    ```

    ```text
    UPDATE accounts SET balance = $1 WHERE id = $2 RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1, new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    4
    ```

[What it adds to your SQL](../concepts/row-versions.md) explains the columns.

## isowatchprocessor

The IsoWatch part of an OpenTelemetry Collector. [Full list](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/processor/isowatchprocessor)

You do not write Go code for it. You add one line to the config of the collector builder:

```yaml title="builder-config.yaml"
processors:
  - gomod: github.com/DCchoudhury15/isowatch/processor/isowatchprocessor v0.1.0
```

| Name | What it does |
|---|---|
| `NewFactory()` | the collector builder calls this |
| `Config`, `WebhookConfig`, `ProtectionConfig` | the settings. You write them [in YAML](configuration.md#the-collector) |
