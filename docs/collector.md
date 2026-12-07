# Running the IsoWatch collector

The IsoWatch processor runs inside an OpenTelemetry Collector. It reads the `isowatch.txn` spans your apps send, finds anomalies, and adds an `isowatch.anomaly` span to the trace of the request that completed each one. It can also count them as metrics, post new ones to a webhook, and protect the transactions involved.

## Build it

```bash
make collector                              # collector/build/isowatch-collector
docker build -f docker/collector.Dockerfile -t isowatch-collector .
```

`collector/config.yaml` is a commented example with every option. `docker-compose.yml` runs it with the demo app.

## Run one checker, see every transaction

IsoWatch finds an anomaly by joining transactions from **different requests**, often from different replicas of your app. So one processor has to see every `isowatch.txn` span for the tables it checks:

- **Run the IsoWatch collector as one instance.** Several replicas would each see part of the traffic and miss the anomalies between them. Load balancing by trace id does not help, because the two sides of an anomaly are different traces.
- **Point every app at it.** The simplest setup is a separate IsoWatch collector next to the collectors you already have. Apps send their IsoWatch spans straight to it with `capture.NewOTLPSink` (see [Running in production](production.md)), and it sends the anomaly spans on to your tracing backend.
- **Put `isowatch` first in the pipeline**, before `batch`, filters and any sampling processor, so nothing is dropped before it is checked.

```yaml
service:
  pipelines:
    traces:
      receivers: [otlp]
      processors: [isowatch, batch]
      exporters: [otlp/backend]
```

The checker keeps recent transactions in memory for `window`. Memory grows with your transaction rate times the window: watch `isowatch_window_transactions` (see [Alerts](alerts.md)). A restart forgets the window, so an anomaly that spans the restart is missed.

### How far one collector goes

One checker adds transactions one at a time, so checking uses about one CPU core: about 330,000 transactions per second in the benchmarks, decoding included (see [Results](results.md#6-speed)). Its timer work (forgetting old transactions, counting lost writes) only looks at what changed, so it stays a few milliseconds even with hundreds of thousands of transactions in the window. Memory is the limit to plan for: at 10,000 transactions per second and the default 2 minute window, the checker holds 1.2 million transactions, about 930 bytes each, so about 1.1 GB. Set `GOMEMLIMIT` to about 80% of the memory you give the collector, so Go's garbage collector works harder as it gets close instead of the process running out of memory.

When one collector is not enough, split the traffic by database cluster. With `group_by: transaction`, every transaction runs on one cluster and row versions never match across clusters, so an anomaly never spans two clusters: one IsoWatch collector per cluster finds everything. With `group_by: trace`, one request may use two clusters, so a split can miss anomalies that cross them.

### If your apps already send to a collector

You do not have to point the apps at a new address. Add a second pipeline to the collector you already run, which sends only the `isowatch.txn` spans on to the IsoWatch collector. This works with the components in collector-contrib v0.162:

```yaml
processors:
  # Keep only the isowatch.txn spans (the filter drops what matches).
  filter/isowatch-only:
    error_mode: ignore
    traces:
      span:
        - 'name != "isowatch.txn"'
  # Your normal pipeline does not need them: IsoWatch sends its anomaly
  # spans to your backend itself.
  filter/no-isowatch:
    error_mode: ignore
    traces:
      span:
        - 'name == "isowatch.txn"'

exporters:
  otlp/isowatch:
    endpoint: isowatch-collector:4317
    tls:
      insecure: true

service:
  pipelines:
    traces:          # your pipeline as it is, plus filter/no-isowatch first
      receivers: [otlp]
      processors: [filter/no-isowatch, probabilistic_sampler, batch]
      exporters: [otlp/backend]
    traces/isowatch:
      receivers: [otlp]
      processors: [filter/isowatch-only, batch]
      exporters: [otlp/isowatch]
```

Each pipeline gets its own copy of the spans from the receiver, so the sampling in your normal pipeline does not drop any `isowatch.txn` span on the way to IsoWatch. Tested with the bank demo (`serve -mode otlp` sending to collector-contrib 0.162.0 with a 10% `probabilistic_sampler`, 200 concurrent buggy deposits): all 202 `isowatch.txn` spans reached the IsoWatch collector, it counted 183 lost writes when the database had really lost 183 deposits, and the normal pipeline got no `isowatch.txn` spans.

This only covers sampling in the collector. If the app itself samples (a head sampler in its SDK), the spans are dropped before they leave the app: use `capture.NewOTLPSink` there (see [Running in production](production.md)).

Any collectors that forward to IsoWatch must all send to the same one instance.

## Options

| Option | Default | What it does |
|---|---|---|
| `window` | `2m` | How long transactions are kept. Must be longer than your longest transaction. |
| `group_by` | `transaction` | `trace` also finds anomalies across one whole request, for example a read and a write in separate statements. |
| `max_depth` | `16` | Longest cycle to look for. |
| `evict_interval` | `5s` | How often old transactions are forgotten and lost writes are counted. |
| `drop_txn_spans` | `true` | Remove the `isowatch.txn` spans after checking. Set `false` to keep them in your backend for debugging. |
| `ignore_tables` | none | Anomalies only on these tables are acceptable. |
| `ignore_names` | none | Transactions with these names may race. |
| `report` | `per_issue` | `per_issue` or `every`. See below. |
| `issue_interval` | `1m` | With `per_issue`, at most one more span per issue in this time. |
| `max_issues` | `1000` | Issues kept in memory. The least recently seen is forgotten first. |
| `webhook.url` | none | Post new issues here. Off when empty. |
| `webhook.timeout` | `5s` | Per request. |
| `webhook.repeat` | `false` | Also post the running count, at most once per `issue_interval`. |
| `protection.dsn` | none | Write protected names to this database. Off when empty. |
| `protection.table` | `isowatch_protected` | The table, also as `schema.table`. Lower case only, the same rule the apps use. |
| `protection.duration` | `0` | How long a name stays protected after the last anomaly it was in, like `24h`. `0`: until someone deletes it from the table. |

Use `${env:NAME}` for secrets, like the webhook URL and the database password.

## Issues: one bug, one report

One bug in one endpoint can happen thousands of times an hour. The processor groups occurrences into **issues**. Two anomalies are the same issue when they have the same kind, the same tables, the same transaction names and the same SQL (with values and spacing removed).

With `report: per_issue` (the default), an issue gets an anomaly span the first time, then at most one more per `issue_interval` with the running count. With `report: every`, each occurrence gets its own span. **Metrics count every occurrence either way.**

The anomaly span carries these attributes:

| Attribute | Meaning |
|---|---|
| `isowatch.issue.id` | Stable id of the issue (16 hex characters) |
| `isowatch.issue.new` | True on the first span of an issue |
| `isowatch.issue.count` | Occurrences so far |
| `isowatch.issue.unreported` | Occurrences since the last span that got no span of their own (only when above 0) |
| `isowatch.issue.first_seen` | When the issue was first seen |
| `isowatch.issue.lost_writes` | Lost writes counted for this issue so far (only when above 0) |
| `isowatch.anomaly.kind`, `.summary`, `.fix`, `.names`, `.steps`, `.traces`, ... | This occurrence: what happened, which SQL, how to fix it, and the traces of the requests involved |
| `isowatch.anomaly.phantom` | `true` when a read by condition (a count) in the cycle missed a row another transaction was writing; left out otherwise |

The processor reads the `isowatch.txn` spans of each batch, so a batch that held only those spans sends nothing on.

## Webhook

```yaml
webhook:
  url: ${env:ISOWATCH_WEBHOOK_URL}
```

The processor posts one JSON message per new issue. It has a `text` field, so a Slack, Mattermost or Rocket.Chat incoming webhook works as is. The other fields are for programs:

```json
{
  "text": "...",
  "event": "new_issue",
  "issue": {"id": "cf503ce7e34c128b", "kind": "lost-update", "tables": ["public.accounts"],
            "names": ["deposit"], "statements": ["..."], "first_seen": "...", "last_seen": "...",
            "count": 1, "lost_writes": 0},
  "anomaly": {"kind": "lost-update", "unexpected": false, "summary": "...", "fix": "...",
              "traces": ["..."], "names": ["deposit"]}
}
```

`event` is `new_issue`, or `repeat` for the counts sent with `repeat: true`. `anomaly.phantom` is added, set to `true`, when a read by condition missed a row (see [How it works](how-it-works.md#5b-a-count-that-missed-a-row-phantoms)).

Posting never slows the pipeline. Messages wait in a queue of 100. If the webhook is down long enough to fill it, new messages are dropped and counted in `isowatch_notifications_dropped{target="webhook"}`. Slack webhook URLs contain a secret, so the URL is never written to the logs.

## Protection from the collector

```yaml
protection:
  dsn: ${env:ISOWATCH_PROTECTION_DSN}
  table: isowatch_protected
  duration: 24h   # optional; 0 (the default) keeps names until deleted
```

The collector sees the traffic of every replica, so it is the best place to decide what to protect. For each anomaly it writes the names of the transactions involved to the protection table. Apps that read the same table (`Config.ProtectionStore`, see [Running in production](production.md#2-share-protection-across-replicas)) then run those names at SERIALIZABLE and retry them. Both sides use the same `protection` package, so they agree on the table.

- Without `duration`, each name is written once per collector process. If you delete it from the table (because you fixed the code), the same bug happening again does not put it back until the collector restarts.
- With `duration`, a name is protected until that long after the last anomaly it was in. An anomaly after half the duration writes the name again and moves the end later. When the end passes, the apps run the name at the normal level again (within one `ProtectionPoll`). If the race is still in the code, the next anomaly protects it again; if it was fixed, nothing more happens. So a fix needs no cleanup of the table.
- A failed write is forgotten, so the next occurrence tries again. A database that is down never slows the pipeline: writes wait in a queue of 256, and dropped ones are counted in `isowatch_notifications_dropped{target="protection"}`.
- Only anomalies where every transaction has a name are acted on. G0 and G1c (which PostgreSQL should never allow) and anomalies that already ran at a level that forbids them are not, because SERIALIZABLE would not help.
- The database user needs `SELECT` and `INSERT` on the table, `UPDATE` too for `duration`, and `CREATE` on the schema if the table does not exist yet.
- Apps older than `duration` ignore the end and keep protecting the name. Upgrade the apps before you set it.

The reason column says what happened, for example:

```text
isowatch: lost-update on public.accounts (issue cf503ce7e34c128b, trace c5590a0cc81ef1ee2939d6efdbfb734a)
```

## Metrics

The processor adds `isowatch_*` metrics to the collector's own metrics endpoint. See [Alerts](alerts.md) for the list and ready-made alert rules.
