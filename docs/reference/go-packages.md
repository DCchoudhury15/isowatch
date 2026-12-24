# Go packages

!!! abstract "In short"

    Most apps import two packages: `capture` and `checker`. Tests add `isowatchtest`. The others are for
    special cases, or are the parts IsoWatch is built from. This page has the names used most. The full
    documentation of each package is on pkg.go.dev.

## Which package you need

| Package | Import it to |
|---|---|
| [capture](#capture) | record what the transactions of a Go app read and write |
| [checker](#checker) | set the options of the check, and read an anomaly |
| [isowatchtest](#isowatchtest) | fail a Go test when a race happens |
| [protection](#protection) | share the protected names between replicas |
| [proxy](#proxy) | run the proxy inside your own program |
| [history](#history) | read the records, for example from a span |
| [rewrite](#rewrite) | see what IsoWatch makes of an SQL statement |
| [isowatchprocessor](#isowatchprocessor) | build a collector with IsoWatch in it |

How they fit together:

```mermaid
flowchart TB
    R["rewrite<br/>changes the SQL"]:::iw
    C["capture<br/>in your app"]:::iw
    X["proxy<br/>other languages"]:::iw
    H["history<br/>the record"]:::iw
    K["checker<br/>finds the race"]:::iw
    P["protection<br/>the list of names"]:::iw
    R --> C
    C --> X
    C --> H --> K
    K -.->|names| P -.-> C
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
```

All need Go 1.26. `capture`, `proxy`, `rewrite`, `isowatchtest` and `isowatchprocessor` also need a C compiler. The
import path always starts with `github.com/DCchoudhury15/isowatch/`.

## capture

Records what each transaction reads and writes. Works with pgx and `database/sql`.

| Name | What it is |
|---|---|
| `New(ctx, db, Config)` | makes a `Monitor`. [All options](configuration.md#the-library) |
| `Monitor.Wrap(pool)` | wraps a pgx pool, so your code stays the same |
| `Monitor.WrapConnector(c)` | the same for `database/sql`, GORM and sqlx |
| `Monitor.Do(ctx, db, opts, fn, ...)` | runs `fn` in a transaction, with retries if it is protected. `DoSQL` for `database/sql` |
| `NewCheckerSink(opts, fn)` | checks inside the app |
| `NewOTLPSink(ctx, opts)` | sends to a collector |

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

[Documentation of capture](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/capture)

## checker

Finds the circles between transactions. It needs no database.

| Name | What it is |
|---|---|
| `Options` | the time window, what to ignore, whole requests. [All options](configuration.md#the-checker) |
| `Anomaly` | one race: `Kind`, `Summary`, `Steps`, `Fix`, `Names()`, `TraceIDs()` |
| `LostUpdate`, `WriteSkew`, `GSingle`, `G2Item`, `G2`, `G1c`, `G0` | the [kinds](../concepts/anomalies.md#the-kinds) |
| `New(Options)` | makes a `Checker`, if you do not use `capture.NewCheckerSink` |
| `Checker.Add(txn)` | adds one transaction and returns the anomalies it completes |
| `Checker.LostWrites()` | how many writes were lost so far |

The lost update from [How it works](../how-it-works.md), written by hand:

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

[Documentation of checker](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/checker)

## isowatchtest

Makes `go test` fail when a race happens. [Find races in tests](../testing.md) is the guide.

| Name | What it is |
|---|---|
| `New(t, pool, options...)` | makes a `Monitor` for the test. [All options](configuration.md#tests) |
| `Concurrently(t, n, fn)` | runs `fn` n times at the same moment |
| `Repeat(rounds)` | does that several times |
| `Monitor.ExpectNoAnomalies()` | fails now if there was a race, or if nothing was checked |
| `Monitor.ExpectAnomaly(kind)` | the test is meant to show this race |
| `NewTrace(ctx)` | gives one call its own trace id, for `GroupByTrace()` |

A complete test is in [Fail a pull request that adds a race](../recipes/ci.md#1-write-the-test).

[Documentation of isowatchtest](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/isowatchtest)

## protection

The list of protected names, in a table that every replica reads.

| Name | What it is |
|---|---|
| `NewPostgres(db, table)` | the list in PostgreSQL. An empty name means the table `isowatch_protected`. Give it to `capture.Config.ProtectionStore` |
| `Postgres.CreateTable(ctx)` | creates the table, if it is not there |
| `Postgres.Add(ctx, name, reason, until)` | protects a name. A zero time means no end |
| `Postgres.Remove(ctx, name)`, `Postgres.List(ctx)` | removes a name, lists the names |
| `CreateTableSQL(table)` | the SQL, for your own migrations |
| `Store` | the interface, to keep the list somewhere else |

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

[Documentation of protection](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/protection)

## proxy

The proxy as a library. Most people run the [program](cli.md#the-proxy) instead.

| Name | What it is |
|---|---|
| `Config` | `Upstream` and `Monitor` are required. TLS with `ClientTLS` and `UpstreamTLS` |
| `New(Config)` | makes a `Proxy` |
| `Proxy.Serve(listener)` | accepts connections until the proxy is closed |
| `Proxy.Shutdown(ctx)` | waits for open connections, then stops |
| `Proxy.Stats()` | connections so far, open connections, and connections closed because of a protocol problem |
| `LoadKeyPair(cert, key)` | a certificate that is read again when the file changes |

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

[Documentation of proxy](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/proxy)

## history

The record of one transaction, and how it is written into a span.

| Name | What it is |
|---|---|
| `Txn` | one committed transaction: name, isolation level, reads, writes, SQL without values |
| `Read`, `Write`, `Version` | one row that was read or written, and one version of a row |
| `EncodeHistory(txn)`, `DecodeHistory(text, txn)` | to and from the attribute [`isowatch.txn.history`](spans-and-metrics.md#isowatchtxn) |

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

[Documentation of history](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/history)

## rewrite

Adds the hidden columns to an SQL statement. The import path is `capture/rewrite`.

| Name | What it is |
|---|---|
| `Make(sql, catalog)` | plans one statement and returns a `Plan` |
| `Plan` | the new SQL, the number of hidden columns, and `Reason` if the statement is left alone |
| `Catalog` | your answer to "is this table watched, and what is its primary key" |
| `Normalize(sql)` | the SQL without its values |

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

[Row versions](../concepts/row-versions.md#what-isowatch-adds-to-your-sql) explains these columns.

[Documentation of rewrite](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/capture/rewrite)

## isowatchprocessor

The processor for an OpenTelemetry Collector. It is a Go module of its own:
`github.com/DCchoudhury15/isowatch/processor/isowatchprocessor`.

| Name | What it is |
|---|---|
| `NewFactory()` | what the collector builder calls. The processor has the type `isowatch` and reads traces |
| `Config`, `WebhookConfig`, `ProtectionConfig` | the settings. You write them [in YAML](configuration.md#the-collector) |

You do not write Go code for it. Add one line to the config of the collector builder:

```yaml title="builder-config.yaml"
processors:
  - gomod: github.com/DCchoudhury15/isowatch/processor/isowatchprocessor v0.1.0
```

[Install the collector](../install.md#the-collector) shows the whole way.

[Documentation of isowatchprocessor](https://pkg.go.dev/github.com/DCchoudhury15/isowatch/processor/isowatchprocessor)

## Where to go next

<div class="iw-next" markdown>
[Add IsoWatch to a Go app <span>The guide, step by step</span>](../adopting.md)
[Configuration <span>Every option and its default</span>](configuration.md)
[Find races in tests <span>With isowatchtest</span>](../testing.md)
</div>
