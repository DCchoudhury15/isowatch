# Metrics and alerts

!!! abstract "In short"

    The collector counts every race and every lost write as a metric. Load one file into
    Prometheus and you get five alerts. An alert tells you **that** it happened. The alert span
    in your tracing tool tells you **what** happened.

## How an alert reaches you

```mermaid
flowchart TB
    C["IsoWatch collector"]:::iw
    P["Prometheus<br/>with alerts.yaml"]:::pg
    Y["You"]:::pg
    T["Your tracing tool<br/>SQL, requests, fix"]:::pg
    C -->|"/metrics, port 8888"| P -->|alert| Y
    C -->|alert spans| T
    Y -.->|search here| T
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

No Prometheus? See [Without Prometheus](#without-prometheus).

## Turn it on

<div class="iw-steps" markdown>

1.  **Let Prometheus reach the metrics.** They are on the collector's own metrics page,
    `http://localhost:8888/metrics`. The Docker image opens it to other machines. In your own
    config, add this:

    ```yaml title="config.yaml"
    service:
      telemetry:
        metrics:
          readers:
            - pull:
                exporter:
                  prometheus:
                    host: 0.0.0.0
                    port: 8888
    ```

2.  **Load the rules.** Copy [collector/alerts.yaml](../collector/alerts.yaml) next to your
    Prometheus config, and add:

    ```yaml title="prometheus.yml"
    rule_files: [alerts.yaml]

    scrape_configs:
      - job_name: isowatch
        static_configs:
          - targets: ["isowatch-collector:8888"]
    ```

3.  **Check that data arrives.** This number grows while your apps send transactions:

    ```bash
    curl -s localhost:8888/metrics | grep isowatch_transactions
    ```

</div>

## Look at these three first

| Metric | The question it answers |
|---|---|
| `isowatch_lost_writes` | **Did we lose data?** Each one is a write that was overwritten by a transaction that never saw it |
| `isowatch_anomalies` | **Where are the races?** The labels name the kind, the table and the transaction |
| `isowatch_transactions` | **Is IsoWatch seeing anything?** If it does not grow, "no races" means nothing |

## The metrics

Real output of the bank demo after 200 deposits at once. The database lost 183 of them, and
`isowatch_lost_writes` says exactly that:

```text
isowatch_anomalies{kind="lost-update",table="public.accounts",txn_name="deposit"} 199
isowatch_anomalies{kind="write-skew",table="public.doctors",txn_name="leave"} 1
isowatch_issues 2
isowatch_lost_writes{table="public.accounts"} 183
isowatch_transactions 202
isowatch_window_transactions 202
```

(The collector may add `otel_scope_*` labels. They are left out here.)

| Metric | Type | Meaning |
|---|---|---|
| `isowatch_anomalies` | counter | races found. Counts every occurrence, also with `report: per_issue`. Labels: `kind`, `table`, `txn_name` |
| `isowatch_lost_writes` | counter | writes that were lost. Counted every 5 seconds. Label: `table` |
| `isowatch_transactions` | counter | transactions received and checked |
| `isowatch_decode_errors` | counter | `isowatch.txn` spans that could not be read |
| `isowatch_notifications_dropped` | counter | messages dropped because the queue was full. Label: `target`, which is `webhook` or `protection` |
| `isowatch_issues` | gauge | issues in memory, at most `max_issues` |
| `isowatch_window_transactions` | gauge | transactions in the checking window, or requests with `group_by: trace`. This is what uses memory |

- **A counter appears when it has something to count.** A new collector shows only the two
  gauges, both 0.
- **The names have no `_total` at the end** on the collector's own page (checked with v0.162).
  If you export the metrics another way, look at the exact names there.
- **More than one table or name** in a race are sorted and joined with a comma. A transaction
  without a name shows as `unnamed`.

??? note "When the count of lost writes is a little low"

    A race you told the collector to ignore can lose writes too, and those must not count. So if
    an ignored race happened in the same 5 seconds, the lost writes of those 5 seconds are not
    counted at all. The number can be too low, never too high.

??? note "Too many different labels"

    To keep the number of series small, `isowatch_anomalies` and `isowatch_lost_writes` together
    keep at most 500 combinations of labels. That can fill up when an app puts ids into
    transaction names. What comes after is counted with `table="other"` and `txn_name="other"`.

## The alert rules

[collector/alerts.yaml](../collector/alerts.yaml) has five rules:

| Alert | It fires when | Severity |
|---|---|---|
| `IsoWatchLostWrites` | the count of lost writes grew in the last 15 minutes | critical |
| `IsoWatchAnomaly` | a count of races grew in the last 10 minutes. One alert for each kind, table and name | warning |
| `IsoWatchSeesNoTransactions` | no transaction arrives any more. It fires about 30 minutes after the last one, or after 15 minutes if there never was one | warning |
| `IsoWatchDecodeErrors` | records arrive but cannot be read | warning |
| `IsoWatchNotificationsDropped` | the webhook or the protection database could not keep up | warning |

!!! warning "The first burst of a new bug can stay quiet"

    Prometheus compares a counter with its older value. A new bug has no older value: its
    counter appears for the first time with, say, 4, and then stays at 4. Prometheus does not see
    that as growing, so `IsoWatchAnomaly` and `IsoWatchLostWrites` fire only when the bug happens
    again.

    To hear about the first time too, turn on the [webhook](collector.md#webhook), which posts
    every new issue. Or add this rule:

    ```yaml
    - alert: IsoWatchNewAnomaly
      expr: sum by (kind, table, txn_name) (isowatch_anomalies unless isowatch_anomalies offset 10m) > 0
      labels:
        severity: warning
      annotations:
        summary: "New {{ $labels.kind }} on {{ $labels.table }} ({{ $labels.txn_name }})"
    ```

??? note "The main rule, if you want to change it"

    ```yaml
    - alert: IsoWatchAnomaly
      expr: sum by (kind, table, txn_name) (increase(isowatch_anomalies[10m])) > 0
      labels:
        severity: warning
      annotations:
        summary: "{{ $labels.kind }} on {{ $labels.table }} ({{ $labels.txn_name }})"
    ```

    The rules in the file are tested with `promtool`: each one fires on the input it is meant
    for, and stays quiet otherwise. Run the tests with `make test-alerts`.

## What to do when an alert fires

| Alert | What it means | Do this first |
|---|---|---|
| `IsoWatchLostWrites` | data is wrong **now**: changes that your app reported as saved are gone | look at the `IsoWatchAnomaly` alerts, they say which table and code. Then [fix the race](recipes/fix-a-race.md), or [protect](concepts/protection.md) the transaction until you have |
| `IsoWatchAnomaly` | two transactions raced | search your tracing tool for spans named `isowatch.anomaly` with that `isowatch.anomaly.kind`. They hold the SQL, the requests and the fix |
| `IsoWatchSeesNoTransactions` | no records arrive, so IsoWatch cannot see a race | check that the apps still send to this collector, and that no sampler or filter stands before `isowatch` |
| `IsoWatchDecodeErrors` | something cut or changed the records on the way, or the apps use a newer IsoWatch than the collector | compare the versions, and upgrade the collector |
| `IsoWatchNotificationsDropped` | Slack messages or names to protect were lost | check that the collector can reach the webhook, or the protection database. `target` says which one |

!!! tip "Keep IsoWatchSeesNoTransactions on"

    When an app stops sending its records, IsoWatch finds nothing, and "no races" looks like
    good news. A changed config or a new sampler is enough for that.

If the race is one you accept, tell the collector to
[ignore](concepts/anomalies.md#ignore-what-you-accept) the table or the name. Then it is not
counted and does not alert.

## Without Prometheus

- **Webhook.** The collector posts each new issue to Slack or any HTTP address. See
  [Webhook](collector.md#webhook).
- **Your tracing tool.** Many can alert on spans: Grafana Tempo with TraceQL, SigNoz, Honeycomb,
  Datadog. Alert on spans named `isowatch.anomaly` with `isowatch.issue.new = true`. That is one
  alert for each new issue.

## Where to go next

<div class="iw-next" markdown>
[Fix the race <span>The five fixes, and when to use which</span>](recipes/fix-a-race.md)
[Read an alert <span>The kinds, the steps and the fix</span>](concepts/anomalies.md)
[The collector <span>Issues, webhook, protection</span>](collector.md)
[Every metric and span <span>The full reference</span>](reference/spans-and-metrics.md)
</div>
