# The IsoWatch collector

!!! abstract "In short"

    The collector receives the records of all your apps and checks them together. It is an
    OpenTelemetry Collector with one extra part, the `isowatch` processor. It turns races into
    alerts, metrics and Slack messages, and it can protect the code that raced. Run **one**
    copy of it.

## What happens to a record

```mermaid
flowchart TB
    R["Receive<br/>one record for each<br/>committed transaction"]:::pg
    G["Group<br/>one transaction, or all<br/>of one request"]:::iw
    K["Check<br/>against everything from<br/>the last 2 minutes"]:::iw
    I["Issue<br/>is it a new bug, or<br/>one seen before?"]:::iw
    S["Alert span, metrics,<br/>webhook message"]:::pg
    P[("Table of<br/>protected names")]:::pg
    R --> G --> K
    K -->|a race| I
    I --> S
    I --> P
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

- The records are spans named `isowatch.txn`. The collector removes them after checking. If
  nothing is left in a batch, nothing is sent on.
- An alert is a span named `isowatch.anomaly`. It is added to the trace of the request that
  completed the race.
- Other spans pass through untouched.

## The smallest config

```yaml title="config.yaml"
receivers:
  otlp:
    protocols:
      http:
        endpoint: 0.0.0.0:4318

processors:
  isowatch:

exporters:
  debug:

service:
  telemetry:
    logs:
      sampling:
        enabled: false     # print every alert, not only the first 10 per second
  pipelines:
    traces:
      receivers: [otlp]
      processors: [isowatch]
      exporters: [debug]
```

=== "Docker image"

    ```bash
    docker run --rm -p 4318:4318 \
      -v "$PWD/config.yaml:/etc/isowatch/config.yaml:ro" \
      ghcr.io/dcchoudhury15/isowatch-collector:0.1.0
    ```

=== "Binary"

    ```bash
    ./isowatch-collector --config config.yaml
    ```

[Install](install.md#the-collector) has the other ways: Kubernetes, from source, or as a part
of a collector you already build.

Now point an app at port 4318, with [`capture.NewOTLPSink`](production.md#1-send-every-transaction-even-when-you-sample)
or with the [proxy](proxy.md#run-it) and `-sink otlp`. A race writes a line with
`isolation anomaly` to the collector's log. The same bug writes at most one more line a minute,
with its count.

To send the alerts to your tracing tool as well, add an exporter:

```yaml
exporters:
  otlp_grpc/backend:
    endpoint: tempo:4317
    tls:
      insecure: true
```

and use `exporters: [debug, otlp_grpc/backend]` in the pipeline. (Older collectors call this
exporter `otlp`.) [collector/config.yaml](../collector/config.yaml) is an example with comments
and every option.

## Run one checker, see every transaction

A race is found by joining two transactions. They come from **different requests**, and often
from different replicas. So one processor has to see them all.

- **Run one copy.** Two copies would each see a part of the traffic and miss the races between
  the parts. Load balancing by trace id does not help: the two sides of a race are different
  traces.
- **Point every app at it.** The simplest setup is a separate IsoWatch collector, next to the
  collectors you already have.
- **Put `isowatch` first in the pipeline,** before `batch`, filters and sampling. Then nothing
  is lost before it is checked:

```yaml
service:
  pipelines:
    traces:
      receivers: [otlp]
      processors: [isowatch, batch]
      exporters: [otlp_grpc/backend]
```

!!! note "A restart forgets"

    The last transactions are kept in memory. A race with one side before a restart and one
    side after it is missed.

### If your apps already send to a collector

You do not have to give the apps a new address. Add a second pipeline to the collector you
already run. It passes on only the IsoWatch records:

```mermaid
flowchart TB
    X["Your apps"]:::pg
    N["Your collector<br/>normal pipeline,<br/>with sampling"]:::pg
    F["Your collector<br/>second pipeline,<br/>only isowatch.txn"]:::pg
    B["Your tracing tool"]:::pg
    C["IsoWatch collector"]:::iw
    X --> N --> B
    X --> F --> C
    C -->|alerts| B
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

??? note "The config for this"

    It uses parts of collector-contrib v0.162.

    ```yaml title="the config of your existing collector"
    processors:
      # Keep only the isowatch.txn spans (the filter drops what matches).
      filter/isowatch-only:
        error_mode: ignore
        traces:
          span:
            - 'name != "isowatch.txn"'
      # Your normal pipeline does not need them: IsoWatch sends its alerts
      # to your tracing tool itself.
      filter/no-isowatch:
        error_mode: ignore
        traces:
          span:
            - 'name == "isowatch.txn"'

    exporters:
      otlp_grpc/isowatch:
        endpoint: isowatch-collector:4317
        tls:
          insecure: true

    service:
      pipelines:
        traces:          # your pipeline as it is, plus filter/no-isowatch first
          receivers: [otlp]
          processors: [filter/no-isowatch, probabilistic_sampler, batch]
          exporters: [otlp_grpc/backend]
        traces/isowatch:
          receivers: [otlp]
          processors: [filter/isowatch-only, batch]
          exporters: [otlp_grpc/isowatch]
    ```

    Each pipeline gets its own copy of the spans. So the sampling in your normal pipeline drops
    no IsoWatch record. The IsoWatch collector then also needs the gRPC receiver on port 4317.

    Tested with the bank demo and collector-contrib 0.162.0 with 10% sampling, 200 buggy
    deposits at once. All 202 records reached the IsoWatch collector. It counted 183 lost writes,
    and the database had really lost 183 deposits. The normal pipeline got no IsoWatch records.

Two things to watch:

- This helps only against sampling **in the collector**. If the app itself samples, the records
  are lost before they leave it. Use `capture.NewOTLPSink` there.
- If several of your collectors pass records on, they must all send to the same one IsoWatch
  collector.

## The settings most people change

```yaml title="config.yaml"
processors:
  isowatch:
    window: 2m
    group_by: trace
    ignore_tables: [page_views]
    ignore_names: [heartbeat]
```

| Setting | Default | What it does |
|---|---|---|
| `window` | `2m` | how long transactions are kept. Must be longer than your longest transaction |
| `group_by` | `transaction` | `trace` checks whole requests, for example a read and a write in separate statements |
| `ignore_tables` | none | races only on these tables are fine |
| `ignore_names` | none | transactions with these names may race |
| `report` | `per_issue` | `every` gives one alert span per occurrence. See [below](#issues-one-bug-one-report) |
| `drop_txn_spans` | `true` | `false` keeps the `isowatch.txn` spans in your tracing tool, to debug |

Every setting, with its default, is in
[Configuration](reference/configuration.md#the-collector). Use `${env:NAME}` for secrets, like
the webhook URL and the database password.

## Issues: one bug, one report

One bug in one endpoint can happen thousands of times an hour. The collector puts them
together as one **issue**. Two races are the same issue when all of these are the same: the
kind, the tables, the transaction names, and the SQL without its values.

| `report` | What you get |
|---|---|
| `per_issue` (default) | an alert span the first time, then at most one more per `issue_interval` (1 minute), with the count so far |
| `every` | an alert span for each occurrence |

**The metrics count every occurrence, in both modes.**

The most useful fields of an alert span:

| Attribute | Meaning |
|---|---|
| `isowatch.issue.id` | stable id of the issue, 16 hex characters |
| `isowatch.issue.new` | true on the first span of an issue |
| `isowatch.issue.count` | how often it happened so far |
| `isowatch.issue.lost_writes` | writes lost to this issue so far. Only there when above 0 |
| `isowatch.anomaly.kind` | what kind of race it is |
| `isowatch.anomaly.summary`, `.steps`, `.fix` | what happened, with the SQL, and how to fix it |
| `isowatch.anomaly.names`, `.traces` | the transactions and the requests involved |

[Spans and metrics](reference/spans-and-metrics.md#spans) lists them all.
The span also links to each request that took part.

??? note "How many issues are remembered"

    The collector keeps up to `max_issues` in memory, 1000 by default. The one that was not seen
    for the longest time is forgotten first. If it happens again, it counts as new.

## Webhook

The collector posts one message for each new issue:

```yaml
processors:
  isowatch:
    webhook:
      url: ${env:ISOWATCH_WEBHOOK_URL}
```

The message has a `text` field, so an incoming webhook of Slack, Mattermost or Rocket.Chat
works as it is. The other fields are for programs:

```json
{
  "text": "IsoWatch found a new lost-update issue on public.accounts in deposit (issue cf503ce7e34c128b). ...",
  "event": "new_issue",
  "issue": {
    "id": "cf503ce7e34c128b", "kind": "lost-update",
    "tables": ["public.accounts"], "names": ["deposit"], "statements": ["..."],
    "first_seen": "...", "last_seen": "...", "count": 1, "lost_writes": 0
  },
  "anomaly": {
    "kind": "lost-update", "unexpected": false,
    "summary": "...", "fix": "...", "traces": ["..."], "names": ["deposit"]
  }
}
```

- **More than the first message.** With `repeat: true` you also get the running count, at most
  once per `issue_interval`. Those messages have `"event": "repeat"`.
- **It never slows the collector.** Up to 100 messages wait in a queue. If the webhook is down
  long enough to fill it, new messages are dropped and counted in
  `isowatch_notifications_dropped{target="webhook"}`.
- **The URL is never written to the logs.** The URL of a Slack webhook contains a secret.

[The webhook message](reference/spans-and-metrics.md#the-webhook-message) explains each field.

## Protection from the collector

The collector sees every replica, so it is the best place to decide what to
[protect](concepts/protection.md). For each race it writes the names of the transactions to a
table. Your apps read the same table, and run those names at SERIALIZABLE.

```mermaid
%%{init: {"sequence": {"mirrorActors": false, "actorMargin": 50, "width": 150, "messageFontSize": 16, "actorFontSize": 17, "noteFontSize": 15}}}%%
sequenceDiagram
    participant A as App, all replicas
    participant C as Collector
    participant T as isowatch_protected
    A->>C: two deposits that raced
    C->>T: write the name "deposit"
    A->>T: read the table, every 5 seconds
    T-->>A: deposit
    Note over A: deposit now runs at<br/>SERIALIZABLE, with retries
```

<div class="iw-steps" markdown>

1.  **Turn it on in the collector.**

    ```yaml
    processors:
      isowatch:
        protection:
          dsn: ${env:ISOWATCH_PROTECTION_DSN}
          table: isowatch_protected
          duration: 24h   # optional. 0, the default, keeps names until deleted
    ```

2.  **Give the apps the same table**, with `Config.ProtectionStore`.
    [Share protection across replicas](production.md#2-share-protection-across-replicas) shows
    the code. The apps have to use the Go library: the proxy does not protect.

3.  **Check the rights of the database user.** It needs `SELECT` and `INSERT` on the table,
    `UPDATE` too for `duration`, and `CREATE` on the schema if the table does not exist yet.

</div>

The column `reason` in the table says what happened:

```text
isowatch: lost-update on public.accounts (issue cf503ce7e34c128b, trace c5590a0cc81ef1ee2939d6efdbfb734a)
```

What `duration` changes:

| | Without `duration` | With `duration: 24h` |
|---|---|---|
| **The name stays** | until someone deletes it | until 24 hours after the last race it was in |
| **After you fixed the code** | delete the name from the table | nothing to do |
| **The race is still in the code** | after you deleted the name, the collector does not write it again until it restarts | the next race protects the name again |

!!! note "What is not acted on"

    - A race where one transaction has **no name**. Give each one
      [a name](adopting.md#3-name-what-runs).
    - The kinds G0 and G1c, which PostgreSQL should never allow, and races at a level that
      forbids them. SERIALIZABLE would not help there.

??? note "Details"

    - With `duration`, a race after half of the time writes the name again, which moves the end
      later. When the end passes, the apps go back to the normal level within one
      `ProtectionPoll`.
    - Writes wait in a queue of 256. A database that is down never slows the collector. Dropped
      writes are counted in `isowatch_notifications_dropped{target="protection"}`. A write that
      failed is tried again at the next race.
    - Apps with a version of IsoWatch from before `duration` ignore the end and keep protecting
      the name. Upgrade the apps before you set it.

## Metrics

The processor adds `isowatch_*` metrics to the collector's own metrics page, by default
`http://localhost:8888/metrics`. [Metrics and alerts](alerts.md) says which ones to look at and
has alert rules you can load. [Spans and metrics](reference/spans-and-metrics.md#metrics) has
the full list.

## How far one collector goes

| | What to plan for |
|---|---|
| **CPU** | about one core for checking. That is about 330,000 transactions per second in the [benchmarks](results.md#6-speed) |
| **Memory** | about 930 bytes for each transaction in the window. This is the limit you reach first |

An example: 10,000 transactions per second and a window of 2 minutes are 1.2 million
transactions, or about 1.1 GB. The metric `isowatch_window_transactions` shows the real number.

Set `GOMEMLIMIT` to about 80% of the memory you give the collector. Then Go cleans up harder
when it gets close to the limit, instead of running out of memory.

??? note "When one collector is not enough"

    Split the traffic by database cluster: one IsoWatch collector for each. With
    `group_by: transaction` this loses nothing. Each transaction runs on one cluster, and row
    versions never match between clusters.

    With `group_by: trace`, one request may use two clusters. A split can then miss races that
    cross them.

    The work on the timer (forgetting old transactions, counting lost writes) looks only at what
    changed. It stays a few milliseconds, even with hundreds of thousands of transactions in the
    window.

## Where to go next

<div class="iw-next" markdown>
[Metrics and alerts <span>What to do when an alert fires</span>](alerts.md)
[Run it in production <span>Sampling, replicas, several databases</span>](production.md)
[Every setting <span>With its default</span>](reference/configuration.md#the-collector)
[Read an alert <span>The kinds, the steps and the fix</span>](concepts/anomalies.md)
</div>
