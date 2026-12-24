# Production setup

In production, your app runs on several servers. The two requests of one problem can run on two of them. So one checker must see
**every** transaction from **every** server.

```mermaid
flowchart LR
    A["Your app<br/>on every server"] -->|records| C["One IsoWatch<br/>collector"] -->|alerts| T["Your tracing tool,<br/>Prometheus, Slack"]
```

If you have one small service on one server, you do not need this page.

## 1. Send all records to one collector { #1-send-every-transaction-even-when-you-sample }

First [start the collector](collector.md). Then use `NewOTLPSink` in your app:

```go
sink, err := capture.NewOTLPSink(ctx, capture.OTLPOptions{
    Endpoint: "otel-collector:4318", // the IsoWatch collector, OTLP over HTTP
    Insecure: true,                  // plain HTTP inside the cluster
    Gzip:     true,
    ExporterOptions: capture.ExporterOptions{
        Logger: slog.Default(),      // says when records start to get lost
    },
})
if err != nil {
    return err
}
defer sink.Shutdown(context.Background()) // sends what is still waiting

mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts"},
    Sink:   sink,
})
```

!!! warning "Do not send the records through your normal tracing"

    Most teams keep only some of their traces, for example 10%. This is called sampling. IsoWatch needs **both** requests of a problem.
    With 10%, it would see only 1 in 100 problems.

    `NewOTLPSink` sends every record. Do not use `NewOTelSink` if you sample.

If the collector is slow or down, your app does not wait. The records are dropped, and `sink.Stats()` counts them.

[Settings](reference/configuration.md#sending-to-a-collector) lists all options.

## 2. Share protection between servers { #2-share-protection-across-replicas }

You need this only if you use [protection](concepts/protection.md).

By default, each server has its own list of protected names, and a restart clears it. With a small table, all servers share one list:

```go
import "github.com/DCchoudhury15/isowatch/protection"

store, err := protection.NewPostgres(plainPool, "") // the table isowatch_protected
if err != nil {
    return err
}
mon, err := capture.New(ctx, pool, capture.Config{
    Tables:          []string{"accounts"},
    Sink:            sink,
    ProtectionStore: store,
    Logger:          slog.Default(), // problems with the table are logged here
})
defer mon.Close() // writes names that are still waiting
```

Use a normal pool here, not one that IsoWatch wraps.

- Every server reads the table every 5 seconds.
- Your requests never wait for this table.
- If the table cannot be reached, each server keeps the names it knows.

The collector can write the names for you. [Turn it on](collector.md#protection-from-the-collector).

### The table

IsoWatch creates it when it adds the first name. You can also create it yourself:

```sql
CREATE TABLE IF NOT EXISTS isowatch_protected (
  name       text PRIMARY KEY,
  reason     text NOT NULL DEFAULT '',
  added_at   timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz  -- NULL: until deleted
);
```

You can add and remove names by hand:

```sql
INSERT INTO isowatch_protected (name, reason) VALUES ('deposit', 'protected by hand');

INSERT INTO isowatch_protected (name, reason, expires_at)
  VALUES ('withdraw', 'for one day', now() + interval '1 day');

DELETE FROM isowatch_protected WHERE name = 'deposit';  -- back to normal
```

The database user needs these rights:

| Right | When |
|---|---|
| `SELECT` and `INSERT` | always |
| `UPDATE` | if names should end by themselves |
| `CREATE` on the schema | only if the table does not exist yet |

**To let names end by themselves,** set `ProtectFor: 24 * time.Hour` in `capture.Config`. The time starts again with each new alert.

## 3. Several databases

Several PostgreSQL servers can send to one collector. IsoWatch keeps them apart by itself.

There is one exception: **copies**. If you made one database from a copy of another, for example a test system from a production backup,
IsoWatch cannot tell them apart. Give the copy its own name:

```go
mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts"},
    Sink:   sink,
    Source: "staging", // the proxy has -source
})
```

## 4. Watch IsoWatch itself

If IsoWatch gets no records, it finds no problems. That looks like good news, but it is not.

- Turn on the [alert](alerts.md#the-alert-rules) `IsoWatchSeesNoTransactions`.
- Look at `sink.Stats()`. `Dropped` and `Failed` should be 0.
- Set `Logger`, so you see problems in your log.

## What it costs

IsoWatch sends one small record for each transaction on a watched table:

| Transaction | Size | With `Gzip` |
|---|---|---|
| reads one row and updates it | 282 bytes | 185 bytes |
| reads 100 rows | 6,787 bytes | 1,227 bytes |

So watch only the tables that matter. Your tracing tool does not store these records. The collector removes them after the check.

One transaction records at most 10,000 rows. You can change this with `MaxReads`.

## Before you go live

- [ ] Every server sends to the same collector, and there is only one.
- [ ] The app uses `NewOTLPSink`, not `NewOTelSink`.
- [ ] `sink.Shutdown` and `mon.Close` run when the app stops.
- [ ] `ProtectionStore` is set, if you use protection.
- [ ] `Source` is set, if one database is a copy of another.
- [ ] The [alerts](alerts.md) are on.
