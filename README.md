# IsoWatch

**IsoWatch tells you when concurrent requests silently corrupt your data in PostgreSQL, and exactly which requests did it.**

**[Documentation](https://dcchoudhury15.github.io/isowatch/)** · [Quickstart](https://dcchoudhury15.github.io/isowatch/quickstart/) · [Fix a bug](https://dcchoudhury15.github.io/isowatch/recipes/fix-a-race/) · [Website](https://isowatch.vercel.app)

## The problem in one example

Two people deposit money into the same account at the same moment:

```
Request A (deposit +50)            Request B (deposit +30)
  SELECT balance  -> 100             SELECT balance  -> 100
  UPDATE balance = 150
  COMMIT                             UPDATE balance = 130
                                     COMMIT
```

The balance ends at **130**. It should be **180**. One deposit is gone.

PostgreSQL reports no error. Both requests return success. Your logs and your monitoring show nothing wrong. This is called a **lost update**, and it is allowed by PostgreSQL's default isolation level (READ COMMITTED). Its cousin, **write skew**, is how two doctors can both go off call at once and leave nobody on call.

These bugs have bankrupted a bitcoin exchange (Flexcoin), created free money on gift cards (Starbucks), and appear in most web apps that researchers check. Today nothing tells you when one happens in production.

## What IsoWatch does

IsoWatch watches the transactions your app runs and raises an alert when one of these anomalies **actually happens**:

```
ANOMALY lost-update: Lost update on public.accounts(1): a transaction wrote this row
based on an old read and replaced 1 newer version(s) it never saw.
    deposit (txn 75d0a9c6) in trace 77c63e5e read public.accounts(1) version 3449: SELECT balance FROM accounts WHERE id = $1
    deposit (txn 95392cf0) in trace 3eed3a5c replaced public.accounts(1) version 3449: UPDATE accounts SET balance = $1 WHERE id = $2
    deposit (txn 95392cf0) in trace 3eed3a5c wrote public.accounts(1) version 3450: UPDATE accounts SET balance = $1 WHERE id = $2
    deposit (txn 75d0a9c6) in trace 77c63e5e replaced public.accounts(1) version 3450: UPDATE accounts SET balance = $1 WHERE id = $2
    fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM accounts WHERE id = $1". Or write it as one
    relative update (for example SET balance = balance + $1) instead of reading and then writing. Or run these transactions
    at REPEATABLE READ or SERIALIZABLE and retry when PostgreSQL returns error 40001.
```

Each alert tells you:

* **What happened**, in plain English.
* **Exactly which requests** were involved (their trace ids), so you can open them in Jaeger, SigNoz, Grafana Tempo or any OpenTelemetry backend.
* **Which SQL statements** read and wrote the row.
* **How to fix it.**

It does not guess. It reports facts. And if you want, it can **protect** those transactions automatically from then on (see below).

## How it knows (the short version)

Every row version in PostgreSQL carries `xmin`, the id of the transaction that wrote it. IsoWatch quietly reads that number:

* When your app runs `SELECT`, IsoWatch adds the row's `xmin` to the query, so it knows **which version** you read.
* When your app runs `UPDATE`, `INSERT` or `DELETE`, IsoWatch adds `RETURNING old.xmin, new.xmin` (new in PostgreSQL 18), so it knows **which version** you replaced.

If request B read version 100 but replaced version 150, B overwrote a write it never saw. That is proof of a lost update, not a guess. IsoWatch builds a graph of these facts and looks for cycles, using the standard model from database research (Adya's thesis, the same model the Jepsen tool Elle uses).

The extra columns are hidden. Your code gets exactly the rows and columns it asked for.

Read more: [How it works](https://dcchoudhury15.github.io/isowatch/how-it-works/)

## See it in 2 minutes (Docker only)

```bash
make demo-up                 # PostgreSQL 18, Jaeger, the IsoWatch collector and a demo bank
make demo-load               # 200 concurrent deposits through the buggy code
make demo-load MODE=-safe    # the same through the fixed code
make demo-load MODE=-auto    # the buggy code, protected by IsoWatch once it sees a problem
```

Then open **http://localhost:16686** (Jaeger), pick the service `bank-demo` and click **Find Traces**. Requests with an anomaly are marked red. Inside each one is an `isowatch.anomaly` span with the kind, the SQL, the fix, and links to the other requests involved. `make demo-down` stops everything.

## Quick start without Docker for the app (5 minutes)

You need Go 1.26+ and Docker (for PostgreSQL).

```bash
# 1. Start PostgreSQL 18
make db

# 2. Run the demo service (a tiny bank with the bug above)
cd examples/bank
go run . serve

# 3. In another terminal, send 200 concurrent deposits
go run . load
```

You will see something like:

```
200 deposits of 1 succeeded in 2.134s
  balance should be: 200
  balance is:        17
  deposits lost:     183

doctors still on call: [] (should never be empty)

IsoWatch saw: map[lost-update:199 write-skew:1]
IsoWatch counted lost writes: 183
```

Now run the fixed version of the same endpoints:

```bash
go run . load -safe
```

```
  deposits lost:     0
doctors still on call: [alice]
IsoWatch saw: map[]
```

The database lost 183 deposits, and IsoWatch counted exactly 183. The fixed code loses nothing, and IsoWatch stays quiet.

## Using it in your app

```bash
go get github.com/DCchoudhury15/isowatch/capture@latest
```

You need PostgreSQL 18+, pgx v5 or `database/sql` (GORM, sqlx, lib/pq), and cgo with a C compiler (IsoWatch parses SQL with the real PostgreSQL parser). See [Installing](https://dcchoudhury15.github.io/isowatch/install/).

```go
import "github.com/DCchoudhury15/isowatch/capture"

mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts", "orders"},      // tables to watch
    Sink:   capture.NewOTelSink(nil),            // send to the collector as spans
})

// Instead of pool.Begin(ctx):
tx, err := mon.Begin(ctx, pool, pgx.TxOptions{})
defer tx.Rollback(ctx)

var balance int
err = tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
_, err = tx.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
err = tx.Commit(ctx)
```

`tx` has the same `Exec`, `Query` and `QueryRow` methods as a pgx transaction, so most code changes only where the transaction starts.

There is also `Do`, which commits for you, and you can **name** each kind of transaction:

```go
err := mon.Do(ctx, pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
    // read and write as usual
    return nil
}, capture.WithName("deposit"))
```

Names appear in alerts, can be ignored, and are what protection works on.

Or wrap the pool once, and keep your code as it is:

```go
db := mon.Wrap(pool) // same Exec, Query, QueryRow as the pool
db.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
db.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
```

Using `database/sql`, GORM or sqlx? Wrap the driver's connector instead:

```go
db := sql.OpenDB(mon.WrapConnector(stdlib.GetConnector(*cfg))) // or pq.NewConnector(dsn)
gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{})
```

Statements outside a transaction are tracked too, so this read-then-write race is found when you check by request (`checker.ByTrace` or `group_by: trace`). `capture.Config{WatchAll: true}` watches every table with a primary key, and `mon.CoverageReport()` shows which of your statements IsoWatch could not check. See [Adding IsoWatch to an existing app](https://dcchoudhury15.github.io/isowatch/adopting/).

**Two ways to check:**

| Mode | How | Good for |
|---|---|---|
| In your app | `capture.NewCheckerSink(...)` | Tests, staging, small services |
| In the collector | `capture.NewOTelSink(nil)` + the IsoWatch collector | Production, many services, alerts in your tracing tool |

If your app samples traces, use `capture.NewOTLPSink(...)` instead of `NewOTelSink`. It sends every transaction to the collector, whatever your sampler decides, so anomalies are not missed. See [Running in production](https://dcchoudhury15.github.io/isowatch/production/).

## Catch races in `go test`

The `isowatchtest` package fails a test when IsoWatch sees a race really happen. Run your code a few times at once and the test tells you which SQL raced and how to fix it:

```go
m := isowatchtest.New(t, pool, isowatchtest.Tables("accounts"))
isowatchtest.Concurrently(t, 20, func(i int) error {
    return m.Do(t.Context(), pool, pgx.TxOptions{}, deposit, capture.WithName("deposit"))
})
// the test fails at the end if any deposit was lost
```

Only the test database needs PostgreSQL 18 or newer. Read more: [Testing with IsoWatch](https://dcchoudhury15.github.io/isowatch/testing/)

## Any language: the proxy

Apps in Ruby, Python, Java, Node or anything else that talks to PostgreSQL can use the IsoWatch proxy instead of the Go library. Start it in front of your database and change only the connection string:

```bash
make proxy
./build/isowatch-proxy -upstream db:5432 -dsn 'postgres://isowatch@db:5432/app' -tables accounts,orders
# then connect your app to proxy-host:6432 instead of db:5432
```

It rewrites statements on watched tables like the library does, removes the extra columns before your app sees the results, and logs each anomaly (or sends the transactions to the collector). sqlcommenter comments in your SQL (`traceparent`, `route`, `controller`, `action`) link the anomalies to your traces and name the transactions. Read more: [The IsoWatch proxy](https://dcchoudhury15.github.io/isowatch/proxy/)

## From finding to fixing: protection

PostgreSQL's SERIALIZABLE level prevents all of these anomalies, but it costs retries, so most apps do not use it everywhere. IsoWatch can apply it **only where it has seen a problem**:

```go
var mon *capture.Monitor
sink := capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
    mon.ProtectFrom(a) // the named transactions in this anomaly now run at SERIALIZABLE
})
mon, _ = capture.New(ctx, pool, capture.Config{Tables: []string{"accounts"}, Sink: sink})
```

After that, `Do` runs those named transactions at SERIALIZABLE and retries them when PostgreSQL asks (error 40001). Everything else keeps running at full speed. You can also call `mon.Protect("deposit")` yourself.

In the tests, the same buggy counter lost 16 increments before IsoWatch protected it, then **0 out of the next 640**. Be aware: the first anomaly still happens (IsoWatch has to see it), retries cost time on very hot rows, and `fn` may run more than once, so it must not send emails or call other services before it commits.

With many replicas, give the Monitor a shared store: make one with `protection.NewPostgres` and set it as `Config.ProtectionStore`. Then a name protected on one replica reaches every replica within seconds and survives restarts. See [Running in production](https://dcchoudhury15.github.io/isowatch/production/#2-share-protection-across-replicas).

## Ignoring what you accept

Some races are fine for you (for example "last seen" timestamps). Ignore them by table or by transaction name:

```go
checker.Options{IgnoreTables: []string{"sessions"}, IgnoreNames: []string{"touch-last-seen"}}
```

The collector has the same settings: `ignore_tables` and `ignore_names`.

## The collector

`processor/isowatchprocessor` is an OpenTelemetry Collector processor. It reads the transaction spans, finds anomalies, and adds an `isowatch.anomaly` span to the trace of the request that completed each one, linked to the other requests.

```bash
make collector                                   # builds collector/build/isowatch-collector
./collector/build/isowatch-collector --config collector/config.yaml
cd examples/bank && go run . serve -mode otlp    # the demo, sending spans to it
```

Each release also has a ready image, `ghcr.io/dcchoudhury15/isowatch-collector`, and binaries for Linux and macOS. See [Installing](https://dcchoudhury15.github.io/isowatch/install/).

One bug that happens a thousand times is one **issue**: one anomaly span, then a running count. The processor can also post new issues to Slack (or any webhook), protect the transactions involved for every replica, and export `isowatch_*` metrics with ready-made alert rules. See [Running the collector](https://dcchoudhury15.github.io/isowatch/collector/) and [Metrics and alerts](https://dcchoudhury15.github.io/isowatch/alerts/).

## Results

All of these were measured against a real PostgreSQL 18. See [Results](https://dcchoudhury15.github.io/isowatch/results/) for details and how to repeat them.

| Check | Result |
|---|---|
| Lost writes counted vs. actually lost (16 workers, 640 increments, 5 runs) | **Exact match every run** (582, 582, 594, 596, 592) |
| The same through `database/sql` (5 runs) | **Exact match every run** (600, 600, 602, 589, 588) |
| False alarms with `SELECT ... FOR UPDATE` | **0** |
| False alarms at SERIALIZABLE (random transfers, every run) | **0** |
| Real race in Gitea, run unchanged through the proxy: 30 comments at once, stored count 4 | **Found** (a count that missed comments being added); no alerts on other paths |
| The same for a label's closed issues (a count over a join): 30 issues closed at once, stored count 3 | **Found** (counts that missed issues closed at the same time) |
| Write skew caught at READ COMMITTED and REPEATABLE READ | **Yes** |
| Protection: increments lost after IsoWatch protected the transaction | **0 of 640** |
| Extra latency per transaction (read + update, local Docker) | **About 20 to 55 microseconds** |
| Checker speed (one CPU core) | **About 500,000 to 600,000 transactions per second** |
| Collector speed, decoding and checking (one CPU core) | **About 330,000 transactions per second** |
| Collector speed, decoding on the other cores (12 cores) | **About 640,000 transactions per second** |

## What it can and cannot see

IsoWatch is careful: when it is not sure it can rewrite a query safely, it runs the query unchanged and simply does not track it. That can cause a missed anomaly, but never a false alarm and never a broken query.

Simple aggregates over one table, like `SELECT count(*) FROM doctors WHERE on_call`, are tracked, also inside an `UPDATE` (`SET n = (SELECT count(*) ...)`), and so is a count that missed a row another transaction was inserting at the same time (a phantom, like [the race we found in Gitea](https://dcchoudhury15.github.io/isowatch/results/#8-real-apps-unchanged-through-the-proxy)). Counts over a join of two tables are followed too, and so are `GROUP BY` queries, writes inside `WITH` queries, `MERGE`, and two transactions that both insert because neither could see the other's row (a double booking), whether the check is an `INSERT ... WHERE NOT EXISTS`, or a `SELECT`, `count(*)` or `SELECT EXISTS` that finds nothing followed by an `INSERT`. It does not yet follow reads inside `WITH` queries, `GROUP BY` with `LIMIT`, `DISTINCT`, `UNION`, subqueries, batches or `COPY`. It needs PostgreSQL 18 or newer, and pgx v5 or `database/sql` in Go (or the proxy for other languages). `mon.CoverageReport()` shows which of your own statements this affects. Read the full list: [Which SQL it can follow](https://dcchoudhury15.github.io/isowatch/reference/sql/)

## Is this new?

Checking for isolation anomalies is a well studied research area. IsoWatch does not invent a new checking algorithm. What it adds, as far as our research found, is doing it **continuously, on real production traffic, for normal applications, using exact row versions, with every alert linked to request traces**. Existing tools work offline on captured logs, predict anomalies that might happen, or test database engines rather than applications.

* [Who has built what](https://dcchoudhury15.github.io/isowatch/prior-art/)
* [Is this a real problem?](https://dcchoudhury15.github.io/isowatch/market-validation/)
* [How people fix it today, and where IsoWatch fits](https://dcchoudhury15.github.io/isowatch/solutions-landscape/)

## Project layout

| Folder | What is in it |
|---|---|
| `history/` | The record of one transaction: rows read, rows written, versions |
| `checker/` | Builds the dependency graph and finds anomalies (no outside dependencies) |
| `capture/` | The pgx and `database/sql` wrappers your app uses |
| `capture/rewrite/` | Adds the hidden version columns to SQL |
| `protection/` | The list of protected names, shared by every replica through PostgreSQL |
| `isowatchtest/` | Fail `go test` when a race really happens |
| `proxy/`, `cmd/isowatch-proxy/` | The PostgreSQL proxy for apps in any language |
| `processor/isowatchprocessor/` | The OpenTelemetry Collector processor |
| `collector/` | Config to build and run the collector |
| `examples/bank/` | The demo service and load generator |
| `docker/`, `docker-compose.yml` | Run everything in Docker |
| `.github/workflows/` | Tests on every push, with a real PostgreSQL 18 and 19, a weekly check for security problems in the packages used, and the release on version tags |
| `scripts/` | The check run before a release (see [RELEASING.md](RELEASING.md)) |
| `docs/`, `mkdocs.yml` | The [documentation site](https://dcchoudhury15.github.io/isowatch/) |
| `site/` | The project web page |

## Running the tests

```bash
make test       # unit tests, no database needed
make db         # start PostgreSQL 18 in Docker
make test-db    # everything, including the real database tests
```

[CONTRIBUTING.md](CONTRIBUTING.md) has the rest. Found a security problem? Please report it privately, see [SECURITY.md](SECURITY.md).

## License

Apache 2.0. See [LICENSE](LICENSE).
