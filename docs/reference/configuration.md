# Settings

All settings with their defaults. Most apps need only two: the tables to watch, and where the records go.

The settings of the proxy are flags. See [Commands](cli.md#the-proxy).

## Go library { #the-library }

```go
mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts", "billing.ledger"},
    Sink:   sink,
})
```

You must set `Sink`, and either `Tables` or `WatchAll`.

| Setting | Default | What it does |
|---|---|---|
| `Tables` | none | the tables to watch |
| `WatchAll` | `false` | watch every table that has a primary key |
| `ExcludeTables` | none | tables to leave out: `schema.table`, `table` or `schema.*` |
| `Sink` | | where the records go. [See below](#sinks) |
| `KeyMode` | `HashKeys` | `RawKeys` shows real primary keys in alerts, not a short code |
| `MaxReads` | `10000` | how many rows one transaction can record. `-1` means no limit |
| `Source` | set by PostgreSQL | the name of this database server. Set it if one is a [copy of another](../production.md#3-several-databases) |
| `Logger` | none | gets warnings, for example if a table cannot be reached |
| `ReportEvery` | off | how often the [report](../adopting.md#4-check-what-isowatch-can-see) is logged |

For [protection](../concepts/protection.md):

| Setting | Default | What it does |
|---|---|---|
| `MaxRetries` | `20` | how often a refused transaction runs again |
| `ProtectFor` | no end | how long a name stays protected after the last alert |
| `ProtectionStore` | none | the [shared list](../production.md#2-share-protection-across-replicas) for several servers |
| `ProtectionPoll` | `5s` | how often the shared list is read |

To name a transaction:

| Call | What it does |
|---|---|
| `capture.WithNameContext(ctx, "deposit")` | names everything that uses this context |
| `capture.WithName("deposit")` | names one transaction, in `mon.Do` or `mon.Begin` |

### Sinks

| Sink | What it does |
|---|---|
| `capture.NewCheckerSink(opts, fn)` | checks in your app, and calls `fn` for each alert |
| `capture.NewOTLPSink(ctx, opts)` | sends everything to a [collector](../collector.md) |
| `capture.NewExporterSink(exporter, opts)` | the same, with your own OpenTelemetry exporter |
| `capture.NewOTelSink(tp)` | sends through your app's tracing. Do not use it if you sample |
| `capture.MultiSink{a, b}` | uses several sinks |
| `capture.SinkFunc(fn)` | calls your own function |

## The checker

These are the fields of `checker.Options`:

| Setting | Default | What it does |
|---|---|---|
| `Window` | `2m` | how long a transaction is remembered. It must be longer than your longest transaction |
| `GroupBy` | `ByTransaction` | `ByTrace` checks [whole requests](../adopting.md#one-request-two-statements) |
| `IgnoreTables` | none | ignore an alert if **every** row in it is in these tables |
| `IgnoreNames` | none | ignore an alert if **any** transaction in it has one of these names |
| `MaxDepth` | `16` | how many transactions one alert can have |
| `MaxVisit` | `10000` | how far one search can go. Problems between two transactions are always found |
| `Compact` | `false` | uses less memory. Then do not use a transaction again after you gave it to the checker, and put this sink last in a `MultiSink` |

## Sending to a collector

These are the fields of `capture.OTLPOptions`:

| Setting | Default | What it does |
|---|---|---|
| `Endpoint` | `localhost:4318` | `host:port` of the collector |
| `URLPath` | `/v1/traces` | the path on the collector |
| `Insecure` | `false` | `true` means HTTP without encryption |
| `Headers` | none | sent with each request, for example for a login |
| `Gzip` | `false` | makes the data smaller |
| `Timeout` | `10s` | the limit for one request |

If `Endpoint` is empty, IsoWatch looks at the variables `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` and `OTEL_EXPORTER_OTLP_ENDPOINT` first.

These are the fields of `ExporterOptions`, inside `OTLPOptions`:

| Setting | Default | What it does |
|---|---|---|
| `Resource` | `resource.Default()` | describes your service. It reads `OTEL_SERVICE_NAME` |
| `MaxQueueSize` | `8192` | how many records can wait. After that, new ones are dropped, and your app does not wait |
| `BatchTimeout` | `1s` | the longest time a record waits |
| `MaxBatchBytes` | 4 MiB | the largest size of one request |
| `Logger` | none | tells you when records get lost |

Call `sink.Shutdown(ctx)` when your app stops. `sink.Stats()` returns `Queued`, `Sent`, `Dropped` and `Failed`.

## The collector

This shows every setting with its default:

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

| Setting | What it does |
|---|---|
| `window` | how long a transaction is remembered. It must be longer than your longest transaction |
| `group_by` | `trace` checks [whole requests](../adopting.md#one-request-two-statements) |
| `max_depth` | how many transactions one alert can have. At least 2 |
| `evict_interval` | how often old transactions are removed and lost writes are counted |
| `drop_txn_spans` | `false` also sends the records to your tracing tool |
| `ignore_tables` | ignore an alert if **every** row in it is in these tables |
| `ignore_names` | ignore an alert if **any** transaction in it has one of these names |
| `report` | `every` sends an alert every time, not one per issue |
| `issue_interval` | with `per_issue`, the shortest time between two alerts for the same issue |
| `max_issues` | how many issues are remembered |
| `webhook.url` | the address for [messages](../collector.md#webhook) |
| `webhook.timeout` | the limit for one message |
| `webhook.repeat` | also send a message when an issue happens again |
| `protection.dsn` | the database with the [protected names](../collector.md#protection-from-the-collector) |
| `protection.table` | the table. It must be the same in your apps |
| `protection.duration` | how long a name stays protected. `0` means until you delete it |

`webhook.url` and `protection.dsn` can contain secrets. Write them as `${env:NAME}`.

## Tests

For `isowatchtest.New(t, pool, ...)`:

| Option | What it does |
|---|---|
| `Tables("accounts", ...)` | watch only these tables. Without it, all tables with a primary key |
| `IgnoreTables(...)` | problems on these tables are fine |
| `IgnoreNames(...)` | problems in transactions with these names are fine |
| `GroupByTrace()` | check [whole requests](../testing.md#whole-requests-groupbytrace) |
| `CheckerOptions(o)` | any other [checker setting](#the-checker). In tests, the `Window` is 1 hour by default |

For `isowatchtest.Concurrently(t, n, fn, ...)`:

| Option | What it does |
|---|---|
| `n` | how many calls run at the same moment |
| `Repeat(rounds)` | do it several times |
