# Running IsoWatch in production

In tests and staging, one process with `capture.NewCheckerSink` is enough. In production you usually have:

- **Trace sampling**, so most requests never reach your tracing backend.
- **Many replicas** of the same app, each seeing only part of the traffic.

Both of these can hide anomalies. This page shows how to set IsoWatch up so they do not.

## 1. Send every transaction, even when you sample

`capture.NewOTelSink` sends each transaction as a span through your app's tracer provider. Your sampler then decides whether the span is kept. With head sampling at rate `p`, an anomaly between two transactions is only seen when **both** were kept: about `p * p` of the time. At 10% sampling that is 1 anomaly in 100.

Use `capture.NewOTLPSink` instead. It has its own tracer provider that keeps every `isowatch.txn` span, and sends them straight to the collector that runs the IsoWatch processor:

```go
sink, err := capture.NewOTLPSink(ctx, capture.OTLPOptions{
    Endpoint: "otel-collector:4318", // OTLP/HTTP receiver of the IsoWatch collector
    Insecure: true,                  // plain HTTP inside the cluster
    Gzip:     true,
})
if err != nil {
    return err
}
defer sink.Shutdown(context.Background()) // sends what is still queued

mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts"},
    Sink:   sink,
})
```

Your app's own tracing does not change. The IsoWatch span still has your request's trace id and the request span as its parent, so an anomaly still links to the requests that caused it. If the request itself was not sampled, its trace in your backend holds only the IsoWatch spans.

| Option | Default | Notes |
|---|---|---|
| `Endpoint` | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, then `OTEL_EXPORTER_OTLP_ENDPOINT`, then `localhost:4318` | host:port |
| `URLPath` | `/v1/traces` | |
| `Insecure` | false (HTTPS) | |
| `Headers` | none | for example an auth header your collector checks |
| `Gzip` | false | the history is repetitive JSON, so this saves a lot |
| `Timeout` | 10s | per export request |
| `MaxQueueSize` | 8192 | spans waiting to be sent |
| `BatchTimeout` | 1s | longest a span waits before it is sent |
| `MaxBatchBytes` | 4 MiB | a new batch starts before one grows past this, so one big transaction cannot make the collector refuse the spans sent with it |
| `Logger` | none | hears when spans start and stop being dropped or failing to send |
| `Resource` | `resource.Default()` | reads `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` |

What it does on purpose:

- **It ignores `OTEL_TRACES_SAMPLER`.** A dropped span hides anomalies.
- **It ignores the attribute length limits** (`OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT` and friends). A cut history cannot be read by the collector.
- **It drops spans when the queue is full** (collector slow or down) instead of slowing your app. That can only hide an anomaly, never invent one. `sink.Stats()` counts them (`Dropped`), and also the spans the collector refused or never got (`Failed`). Every span ends up `Sent`, `Dropped` or `Failed`. Set `Logger` to hear when dropping or failing starts and stops.

To use another exporter (for example OTLP over gRPC), build it yourself and pass it to `capture.NewExporterSink(exporter, capture.ExporterOptions{...})`.

**Cost:** one span per committed transaction on a watched table. Watch only the tables where races matter.

The biggest part of the span is the `isowatch.history` attribute: one entry per row read or written, plus the SQL text of each statement. Measured on PostgreSQL 18.6 with a table `accounts (id bigint, owner text, balance bigint)`:

| Transaction | Rows read / written | `isowatch.history` | With `Gzip: true` |
|---|---|---|---|
| read one balance, then update it | 1 / 1 | 282 bytes | 185 bytes |
| `SELECT ... WHERE id <= 100` | 100 / 0 | 6,787 bytes | 1,227 bytes |

The size grows with the number of rows and with the length of the keys and of the SQL. A transaction records at most `Config.MaxReads` rows as read (10,000 by default, about 700 KB of history), so one report or export cannot make a span of many megabytes. `mon.Stats().ReadsCut` counts the transactions that hit the limit. Gzip only shrinks what goes over the network: the collector unpacks the span before it checks it. So in your tracing backend the size is the one in the third column. Keep `drop_txn_spans: true` (the default) in the collector: the `isowatch.txn` spans are removed after checking and only the anomaly spans reach your backend. Set it to `false` only for debugging.

## 2. Share protection across replicas

Protection (see the README) makes a transaction name run at SERIALIZABLE once IsoWatch has seen it race. By default the list of protected names lives in the memory of one process. So with many replicas:

- a replica only protects what **its own** checker saw, and
- a restart forgets everything.

Give the Monitor a shared store and every replica reads the same list:

```go
import "github.com/DCchoudhury15/isowatch/protection"

store, err := protection.NewPostgres(plainPool, "") // table isowatch_protected
if err != nil {
    return err
}
mon, err := capture.New(ctx, pool, capture.Config{
    Tables:          []string{"accounts"},
    Sink:            sink,
    ProtectionStore: store,
    Logger:          slog.Default(), // store problems are logged here
})
defer mon.Close() // writes names that are still pending
```

How it behaves:

- The Monitor loads the names when it starts and reads them again every `ProtectionPoll` (default 5s). A name protected on one replica reaches the others within one poll.
- `Protect`, `ProtectFrom` and `Unprotect` change the store **in the background**, never on the goroutine that called them.
- Names survive restarts, because they are in the database.
- **If the store cannot be reached**, nothing fails. The Monitor keeps the names it last knew, keeps retrying its writes, and logs the first failure and the recovery to `Config.Logger`. This also holds when the store is down at startup.
- Give the store a **plain pool**. IsoWatch refuses to watch the protection table itself (it is an error to list it in `Config.Tables`).

In the tests, two replicas share one table. After replica A sees a lost update, replica B runs the same name at SERIALIZABLE within one poll, and a counter run on both loses 0 of 640 increments.

### The table

```sql
CREATE TABLE IF NOT EXISTS isowatch_protected (
  name       text PRIMARY KEY,
  reason     text NOT NULL DEFAULT '',
  added_at   timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz  -- NULL: until deleted
);
```

The store creates it on the first `Add`. You can pass another name, also with a schema (`"isowatch.protected"`). Only lower case plain names are allowed, so the name means the same table with or without quotes.

The table is the whole contract. Anything that can write to it can protect a name for every replica, for example by hand:

```sql
INSERT INTO isowatch_protected (name, reason) VALUES ('deposit', 'protected by hand');
INSERT INTO isowatch_protected (name, reason, expires_at)
  VALUES ('withdraw', 'for one day', now() + interval '1 day');
DELETE FROM isowatch_protected WHERE name = 'deposit';  -- back to normal
```

A name whose `expires_at` has passed is not protected; the database's clock decides, so every replica agrees. A table made by an older version gets the `expires_at` column the first time the store uses it, if the app's user owns the table. If not, the table keeps working as before, without ends.

The user needs `SELECT` and `INSERT` on the table, and `UPDATE` to protect a name with an end. Without `UPDATE`, names without an end still work.

### Protection that ends

By default a protected name stays protected until someone deletes it. With `Config.ProtectFor`, a name that `ProtectFrom` protects runs at SERIALIZABLE for that long after the last anomaly it was in, and then at your normal level again:

```go
capture.Config{
    // ...
    ProtectionStore: store,
    ProtectFor:      24 * time.Hour,
}
```

If the race was fixed in the meantime, nothing more happens and the table needs no cleanup. If not, IsoWatch sees it again and protects the name again. The end is written with the name, so every replica stops at the same time, also those without `ProtectFor`. Names given to `Protect` have no end. The collector has the same setting, `protection.duration`.

Only **named** transactions can be protected. Give each kind of transaction a name with `capture.WithName`.

## 3. Several databases

Each transaction carries the name of the PostgreSQL cluster it ran on. By default that is the cluster's system identifier, which every role can read. Row versions from two clusters never match in the checker, even when the table, the key and the xmin are the same, so several clusters can send to one collector.

One case needs your help: **physical copies**. A cluster made from a disk snapshot, `pg_basebackup` or a promoted replica keeps the system identifier and the xmin of every row. If such a copy (for example staging restored from production) sends to the same collector as the original, name each one yourself:

```go
mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts"},
    Sink:   sink,
    Source: "staging", // the proxy has -source
})
```

`mon.Source()` shows the name in use. If the role may not call `pg_control_system()`, it is empty and IsoWatch logs a warning to `Config.Logger`.

## Checklist

- PostgreSQL 18 or newer, pgx v5 or `database/sql`.
- Transactions started with `mon.Do` or `mon.Begin`, each kind named with `capture.WithName`.
- `capture.NewOTLPSink` (not `NewOTelSink`) if you sample traces. Call `Shutdown` when the app stops.
- A collector with the IsoWatch processor that every replica sends to. See [the collector](../README.md#the-collector).
- `Config.ProtectionStore` if you use protection with more than one replica. Call `mon.Close` when the app stops.
- `Config.Logger` set, so you hear about a store that cannot be reached.
- `Config.Source` set if two clusters are physical copies of each other and send to one collector.
- Watch `sink.Stats()`: `Dropped` or `Failed` above zero means the collector missed transactions.
