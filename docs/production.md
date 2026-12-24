# Run IsoWatch in production

!!! abstract "In short"

    In production you have two new problems: traces are sampled, and the app runs in many
    copies. Both can hide a race. The answer is to send **every** transaction, from **every**
    replica, to **one** collector.

## The setup

```mermaid
flowchart TB
    R["Your app<br/>replica 1, 2, 3"]:::pg
    C["One IsoWatch<br/>collector"]:::iw
    B["Your tracing tool,<br/>Prometheus, Slack"]:::pg
    T[("Table<br/>isowatch_protected")]:::pg
    R -->|records| C
    C -->|alerts| B
    C -->|names to protect| T
    T -.->|"every replica reads it<br/>every 5 seconds"| R
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

- **One collector** sees both sides of a race, also when they ran on different replicas.
- **One table** holds the names of the transactions to protect. This part is optional.

For tests, staging or a single small service, one process with `capture.NewCheckerSink` is
enough. Then you need nothing from this page.

## 1. Send every transaction, even when you sample

Most teams keep only a part of their traces, for example 10%. A race needs **two**
transactions. IsoWatch sees it only when both are kept.

| Traces you keep | Races you can see |
|---|---|
| 100% | all of them |
| 50% | 1 in 4 |
| 10% | 1 in 100 |

So send the records around your sampler. `capture.NewOTLPSink` keeps every one of them, and
sends them straight to the collector:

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

Your app's own tracing does not change. The record still has the trace id of your request, so
an alert links to the requests that caused it. If the request itself was not sampled, its
trace in your tracing tool holds only the IsoWatch spans.

| Option | Default | What it does |
|---|---|---|
| `Endpoint` | `localhost:4318` | `host:port` of the collector. When empty, the variables `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` and `OTEL_EXPORTER_OTLP_ENDPOINT` are used first |
| `Insecure` | false | plain HTTP instead of HTTPS |
| `Headers` | none | for example a login header your collector checks |
| `Gzip` | false | makes the requests several times smaller |
| `Logger` | none | hears when records start and stop getting lost |

Queue size, batch size and timeouts are in
[Configuration](reference/configuration.md#sending-to-a-collector).

!!! warning "Do not use NewOTelSink when you sample"

    `capture.NewOTelSink` sends the records through your app's own tracing, so your sampler
    drops some of them. That is where the numbers in the first table come from.

??? note "What the sink does on purpose"

    - **It ignores `OTEL_TRACES_SAMPLER`.** A dropped record hides races.
    - **It ignores the attribute length limits** (`OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT` and
      similar). The collector cannot read a record that was cut.
    - **It drops records when its queue is full**, because the collector is slow or down. It
      never slows your app. That can hide a race, but never invent one.

??? note "Another exporter, such as OTLP over gRPC"

    Build the exporter yourself and pass it to
    `capture.NewExporterSink(exporter, capture.ExporterOptions{...})`. The rest is the same.

### What it costs

One span per committed transaction on a watched table. So watch only the tables where races
matter.

Most of a span is the attribute `isowatch.txn.history`: one entry for each row that was read or
written, plus the SQL of each statement. Measured on PostgreSQL 18.6, on a table
`accounts (id bigint, owner text, balance bigint)`:

| Transaction | Rows read, written | Size | With `Gzip: true` |
|---|---|---|---|
| read one balance, then update it | 1, 1 | 282 bytes | 185 bytes |
| `SELECT ... WHERE id <= 100` | 100, 0 | 6,787 bytes | 1,227 bytes |

- The size grows with the number of rows, and with the length of the keys and the SQL.
- **There is a limit.** One transaction records at most `Config.MaxReads` rows as read: 10,000
  by default, about 700 KB. `mon.Stats().ReadsCut` counts the transactions that hit it.
- **Your tracing tool does not store these spans.** The collector removes them after checking
  and sends on only the alerts. That is `drop_txn_spans: true`, the default. Set it to `false`
  only to debug: your tracing tool then gets the full size, because Gzip only helps on the way.

## 2. Share protection across replicas

[Protection](concepts/protection.md) runs a transaction at SERIALIZABLE once IsoWatch has
seen it race. By default, the list of protected names is in the memory of one process. With
many replicas that is not enough:

- a replica protects only what **its own** checker saw,
- a restart forgets everything.

Give every replica the same list, in a small table:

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

Use a **plain pool** for the store, not one wrapped by IsoWatch. IsoWatch refuses to watch
this table.

Who writes the names? The collector is the best place, because it sees every replica. Turn it
on with [Protection from the collector](collector.md#protection-from-the-collector).

What you can count on:

- **A name reaches every replica within one poll.** Each replica reads the table when it
  starts and then every `ProtectionPoll` (5 seconds by default).
- **Your requests never wait for the table.** `Protect`, `ProtectFrom` and `Unprotect` change
  it in the background.
- **Names survive a restart.**
- **If the table cannot be reached, nothing fails**, also not at startup. Each replica keeps
  the names it last knew and tries again. `Logger` gets the first failure and the recovery.

In the tests, two replicas share one table. After replica A sees a lost update, replica B runs
the same name at SERIALIZABLE within one poll. A counter run on both then loses 0 of 640
increments.

!!! note "Only named transactions can be protected"

    Name each kind of transaction with `capture.WithName` or
    [per route](adopting.md#3-name-what-runs).

### The table

The store makes it when the first name is added:

```sql
CREATE TABLE IF NOT EXISTS isowatch_protected (
  name       text PRIMARY KEY,
  reason     text NOT NULL DEFAULT '',
  added_at   timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz  -- NULL: until deleted
);
```

Anything that can write to it can protect a name for every replica. You can do it by hand:

```sql
INSERT INTO isowatch_protected (name, reason) VALUES ('deposit', 'protected by hand');

INSERT INTO isowatch_protected (name, reason, expires_at)
  VALUES ('withdraw', 'for one day', now() + interval '1 day');

DELETE FROM isowatch_protected WHERE name = 'deposit';  -- back to normal
```

| Right on the table | Needed for |
|---|---|
| `SELECT` and `INSERT` | always |
| `UPDATE` | names that end. Without it, names without an end still work |
| `CREATE` on the schema | only if the table does not exist yet |

??? note "Another table name, and tables from older versions"

    You can pass another name, also with a schema: `"isowatch.protected"`. Only plain lower case
    names are allowed, so the name means the same table with and without quotes.

    A table made by an older version gets the `expires_at` column the first time the store uses
    it, if the app's user owns the table. If not, it keeps working as before, without ends.

### Protection that ends

By default a name stays protected until someone deletes it. With `ProtectFor` it ends by
itself, that long after the last race it was in:

```go
capture.Config{
    // ...
    ProtectionStore: store,
    ProtectFor:      24 * time.Hour,
}
```

- **You fixed the race?** Protection ends, and nothing more happens. The table needs no cleanup.
- **You did not?** IsoWatch sees the race again and protects the name again.

The end is written next to the name, and the clock of the database decides. So every replica
stops at the same time, also those without `ProtectFor`. Names you pass to `Protect` yourself
have no end. The collector has the same setting, `protection.duration`.

## 3. Several databases

Several PostgreSQL clusters can send to one collector. Each record carries the name of the
cluster it ran on: its system identifier, which every role can read. So row versions of two
clusters are never mixed up, even when the table, the key and the version number are the same.

!!! warning "Give copies of a cluster their own name"

    A cluster made from a disk snapshot, with `pg_basebackup`, or from a promoted replica keeps
    the system identifier and the version number of every row. If such a copy sends to the same
    collector as the original, IsoWatch cannot tell them apart. An example is a staging database
    restored from production.

```go
mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts"},
    Sink:   sink,
    Source: "staging", // the proxy has -source
})
```

`mon.Source()` shows the name in use. If the role may not call `pg_control_system()`, the name
is empty, and IsoWatch logs a warning to `Config.Logger`.

## 4. Watch IsoWatch itself

When IsoWatch gets no records, it finds no races. That looks like good news, but it is not.

| Look at | What it tells you |
|---|---|
| `sink.Stats()` | `Dropped`: the queue was full. `Failed`: the collector refused the records or could not be reached. Above 0 means the collector missed transactions |
| `Config.Logger` | hears about a protection table that cannot be reached |
| the alert `IsoWatchSeesNoTransactions` | fires when nothing reaches the collector. See [Metrics and alerts](alerts.md#the-alert-rules) |
| `mon.CoverageReport()` | the statements IsoWatch [cannot follow](adopting.md#4-check-what-isowatch-can-see) |

Every record ends up as `Sent`, `Dropped` or `Failed`.

## Checklist

- [ ] PostgreSQL is 18 or newer, and the app uses pgx v5 or `database/sql`.
- [ ] The pool is wrapped, or transactions start with `mon.Do` or `mon.Begin`. Each kind has
      a name.
- [ ] The sink is `capture.NewOTLPSink`, not `NewOTelSink`, if you sample traces.
- [ ] `sink.Shutdown` and `mon.Close` run when the app stops.
- [ ] Every replica sends to the same [collector](collector.md), and there is only one.
- [ ] `ProtectionStore` is set, if you use protection with more than one replica.
- [ ] `Logger` is set, on the monitor and on the sink.
- [ ] `Source` is set, if two clusters are copies of each other.
- [ ] Someone looks at `sink.Stats()` or has the [alerts](alerts.md) on.

## Where to go next

<div class="iw-next" markdown>
[Run the collector <span>The one checker all replicas send to</span>](collector.md)
[Set up alerts <span>What to do when each one fires</span>](alerts.md)
[Watch first, then protect <span>Roll it out in careful steps</span>](recipes/watch-then-protect.md)
[What protection promises <span>And what it costs</span>](concepts/protection.md)
</div>
