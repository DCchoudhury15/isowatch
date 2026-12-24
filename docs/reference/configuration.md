# Configuration

!!! abstract "In short"

    Every option of the Go library, the collector and the test package, with its default. Most apps set
    two: the tables to watch, and where to send what was seen. The flags of the proxy are in
    [Commands and flags](cli.md).

| You set up | Go to |
|---|---|
| A Go app | [The library](#the-library), then [The checker](#the-checker) or [Sending to a collector](#sending-to-a-collector) |
| The collector | [The collector](#the-collector) |
| `go test` | [Tests](#tests) |
| The proxy | [The proxy's flags](cli.md#the-proxy) |

## The library

`capture.New(ctx, db, capture.Config{...})` returns a `Monitor`. `db` is a pgx pool or connection. For
`database/sql`, use `capture.SQLQuerier(db)`.

```go
mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts", "billing.ledger"},
    Sink:   sink,
})
```

### Required

| Option | Type | Meaning |
|---|---|---|
| `Sink` | `capture.Sink` | Where each committed transaction goes. See [Sinks](#sinks) |
| `Tables` | `[]string` | The tables to watch, like `accounts` or `billing.ledger`. Each must be a plain table with a primary key. Can be empty with `WatchAll` |

`New` returns an error if the server is older than PostgreSQL 18, a table does not exist, is partitioned or a view, or has no primary key.

### What is watched

| Option | Type | Default | Meaning |
|---|---|---|---|
| `WatchAll` | `bool` | `false` | Also watch every plain table with a primary key that exists when `New` runs. The others are skipped, see `mon.SkippedTables()` |
| `ExcludeTables` | `[]string` | none | Never watch these: `schema.table`, `table` (in any schema) or `schema.*` |
| `KeyMode` | `capture.KeyMode` | `HashKeys` | `HashKeys` stores a short hash of each primary key. `RawKeys` stores the value, so alerts are easier to read |
| `MaxReads` | `int` | `10000` | The most rows one transaction records as read. Rows after that are not recorded, which can hide a race but never invent one. `-1` means no limit |
| `Source` | `string` | the system identifier of the cluster | The name of this PostgreSQL cluster. Set it when two clusters are [copies of each other](../production.md#3-several-databases) |

### Protection options

They only matter when you use [protection](../concepts/protection.md).

| Option | Type | Default | Meaning |
|---|---|---|---|
| `MaxRetries` | `int` | `20` | How often `Do` and `DoSQL` retry a protected transaction that PostgreSQL rejected |
| `ProtectFor` | `time.Duration` | `0`, no end | How long a name stays protected after `ProtectFrom` |
| `ProtectionStore` | `protection.Store` | none | Where all replicas share the names, for example `protection.NewPostgres(pool, "")`. Without it, the list is in the memory of one process |
| `ProtectionPoll` | `time.Duration` | `5s` | How often the store is read |

### Logs

| Option | Type | Default | Meaning |
|---|---|---|---|
| `Logger` | `*slog.Logger` | none | Gets problems that do not stop your app, such as a protection table that cannot be reached |
| `ReportEvery` | `time.Duration` | `0`, off | How often the [coverage report](../adopting.md#4-check-what-isowatch-can-see) is written to `Logger` |

### Per transaction

| Call | Meaning |
|---|---|
| `capture.WithName("deposit")` | An option for `mon.Begin` and `mon.Do`: the name of this transaction |
| `capture.WithNameContext(ctx, "deposit")` | The same through the context, for every transaction that uses it. `WithName` wins |

### Sinks

| Sink | Use it to |
|---|---|
| `capture.NewCheckerSink(opts, fn)` | check inside your app and call `fn` for each anomaly. See [The checker](#the-checker) |
| `capture.NewOTLPSink(ctx, opts)` | send every transaction to a collector. See [Sending to a collector](#sending-to-a-collector) |
| `capture.NewExporterSink(exporter, opts)` | the same with your own OpenTelemetry exporter, for example OTLP over gRPC |
| `capture.NewOTelSink(tp)` | use the tracer provider of your app. If your app samples traces, transactions are lost |
| `capture.MultiSink{a, b}` | send to several sinks |
| `capture.SinkFunc(fn)` | call your own function |

## The checker

`checker.Options` is used by `capture.NewCheckerSink`, `checker.New` and
`isowatchtest.CheckerOptions`. The collector has the same settings in YAML.

| Option | Type | Default | Meaning |
|---|---|---|---|
| `Window` | `time.Duration` | `2m` | How long a committed transaction is kept. Must be longer than your longest transaction |
| `GroupBy` | `checker.GroupMode` | `ByTransaction` | `ByTrace` checks [whole requests](../adopting.md#one-request-two-statements): all transactions with one trace id count as one |
| `IgnoreTables` | `[]string` | none | Ignore an anomaly when **every** row in it is in one of these tables. `table` or `schema.table` |
| `IgnoreNames` | `[]string` | none | Ignore an anomaly when **any** transaction in it has one of these names |
| `MaxDepth` | `int` | `16` | The longest circle to look for |
| `MaxVisit` | `int` | `10000` | How many transactions one search may visit. All searches for one new transaction together visit at most 16 times this number. Circles of two are always found |
| `Compact` | `bool` | `false` | Keep less of each transaction in memory. `Anomaly.Txns` then has no reads and writes. Do not use a transaction after you gave it to the checker. In a `MultiSink`, put this sink last |

`NewCheckerSink` forgets old transactions every 5 seconds. With `checker.New` you call `Evict` yourself.

## Sending to a collector

`capture.NewOTLPSink(ctx, capture.OTLPOptions{...})` sends each transaction as a span over OTLP/HTTP.

| Option | Type | Default | Meaning |
|---|---|---|---|
| `Endpoint` | `string` | see below | `host:port` of the collector, like `otel-collector:4318` |
| `URLPath` | `string` | `/v1/traces` | The path on the collector |
| `Insecure` | `bool` | `false` | `true` uses HTTP in place of HTTPS |
| `Headers` | `map[string]string` | none | Sent with every request, for example to log in |
| `Gzip` | `bool` | `false` | Compress each batch. It makes requests [several times smaller](../production.md#what-it-costs) for transactions that read many rows |
| `Timeout` | `time.Duration` | `10s` | The limit for one request |

Without `Endpoint`, the first of these that is set is used: the environment variable
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, then `OTEL_EXPORTER_OTLP_ENDPOINT`, then `localhost:4318`.

These options are the same for `NewOTLPSink` and `NewExporterSink`. In `OTLPOptions` they go into the field
`ExporterOptions`:

| Option | Type | Default | Meaning |
|---|---|---|---|
| `Resource` | `*resource.Resource` | `resource.Default()` | Describes your service. The default reads `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` |
| `MaxQueueSize` | `int` | `8192` | How many spans may wait. When it is full, new ones are dropped, and your app does not wait |
| `BatchTimeout` | `time.Duration` | `1s` | The longest a span waits before it is sent |
| `MaxBatchBytes` | `int` | 4 MiB | A new batch starts before one grows past this size |
| `Logger` | `*slog.Logger` | none | Hears when spans start and stop being dropped, or cannot be sent |

- A batch has at most 512 spans.
- **Every transaction is sent.** `OTEL_TRACES_SAMPLER` and the span limits of OpenTelemetry are ignored on purpose:
  a missing transaction can hide a race.
- `sink.Stats()` returns `Queued`, `Sent`, `Dropped` and `Failed`. Call `sink.Shutdown(ctx)` when the
  app stops.

## The collector

The settings of the `isowatch` processor. All are optional.

```yaml title="config.yaml"
processors:
  isowatch:
    window: 2m
    group_by: transaction
    max_depth: 16
    evict_interval: 5s
    drop_txn_spans: true
    ignore_tables: []
    ignore_names: []
    report: per_issue
    issue_interval: 1m
    max_issues: 1000
    webhook:
      url: ""
      timeout: 5s
      repeat: false
    protection:
      dsn: ""
      table: isowatch_protected
      duration: 0
```

This shows every setting with its default, so an empty `isowatch:` does the same.

| Setting | Default | Meaning |
|---|---|---|
| `window` | `2m` | How long a transaction is kept. Must be longer than your longest transaction |
| `group_by` | `transaction` | `trace` checks whole requests |
| `max_depth` | `16` | The longest circle to look for. At least 2 |
| `evict_interval` | `5s` | How often old transactions are forgotten, and lost writes are counted |
| `drop_txn_spans` | `true` | Remove the `isowatch.txn` spans after they were checked. `false` sends them on to your tracing tool |
| `ignore_tables` | none | Ignore an anomaly when **every** row in it is in one of these tables |
| `ignore_names` | none | Ignore an anomaly when **any** transaction in it has one of these names |
| `report` | `per_issue` | `every` adds one alert span for each occurrence |
| `issue_interval` | `1m` | With `per_issue`: at most one more span for each issue in this time |
| `max_issues` | `1000` | How many issues are kept in memory. The one not seen for the longest time is forgotten first |
| `webhook.url` | empty, off | An `http` or `https` address that gets [a message](spans-and-metrics.md#the-webhook-message) for each new issue |
| `webhook.timeout` | `5s` | The limit for one message |
| `webhook.repeat` | `false` | Also send the new count when an issue happens again, at most once per `issue_interval` |
| `protection.dsn` | empty, off | The database with the table of protected names. See [Protection from the collector](../collector.md#protection-from-the-collector) |
| `protection.table` | `isowatch_protected` | The table. It must be the same as in your apps |
| `protection.duration` | `0`, no end | How long a name stays protected after the last anomaly it was in |

Use `${env:NAME}` for `webhook.url` and `protection.dsn`, because they can contain secrets. The collector does not print
their values.

## Tests

`isowatchtest.New(t, pool, options...)`:

| Option | Default | Meaning |
|---|---|---|
| `Tables("accounts", ...)` | every plain table with a primary key on the `search_path` of the pool | The tables to watch |
| `IgnoreTables(...)` | none | Races on only these tables are fine |
| `IgnoreNames(...)` | none | Transactions with these names may race |
| `GroupByTrace()` | off | Check [whole requests](../testing.md#whole-requests-groupbytrace). Each call then needs its own trace id, from `isowatchtest.NewTrace(ctx)` |
| `CheckerOptions(o)` | | Any other [checker option](#the-checker). A `Window` of 0 becomes 1 hour here, so the whole test stays in memory |

`isowatchtest.Concurrently(t, n, fn, options...)`:

| Option | Default | Meaning |
|---|---|---|
| `n` | required | How many calls start at the same moment. Give the pool at least as many connections (`MaxConns`) |
| `Repeat(rounds)` | 1 round | Do the whole burst this many times |

`isowatchtest` always uses `RawKeys`, so the report shows the real ids. It takes a `*pgxpool.Pool`.

## Where to go next

<div class="iw-next" markdown>
[Commands and flags <span>The proxy, make, the demo bank</span>](cli.md)
[Spans and metrics <span>What IsoWatch sends out</span>](spans-and-metrics.md)
[Go packages <span>The names used most, with examples</span>](go-packages.md)
[Add IsoWatch to a Go app <span>The guide that uses these options</span>](../adopting.md)
</div>
