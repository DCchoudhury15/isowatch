# Metrics and alerts

The [collector](collector.md) counts every problem. Prometheus can read these numbers and alert you. If you do not use Prometheus,
[see below](#without-prometheus).

## Turn it on

1. **Open the metrics port.** The Docker image already does this. In your own config, add:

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

2. **Load the alert rules.** Copy [collector/alerts.yaml](../collector/alerts.yaml) next to your Prometheus config, and add:

    ```yaml title="prometheus.yml"
    rule_files: [alerts.yaml]

    scrape_configs:
      - job_name: isowatch
        static_configs:
          - targets: ["isowatch-collector:8888"]
    ```

3. **Check that it works.** This number should grow:

    ```bash
    curl -s localhost:8888/metrics | grep isowatch_transactions
    ```

## The metrics

Look at these three first:

| Metric | The question it answers |
|---|---|
| `isowatch_lost_writes` | Did we lose data? |
| `isowatch_anomalies` | Where do problems happen? It shows the kind, the table and the name |
| `isowatch_transactions` | Does IsoWatch see anything? If this does not grow, "no problems" means nothing |

A real example from the [demo](quickstart.md), after 200 deposits. The bank lost 183:

```text
isowatch_anomalies{kind="lost-update",table="public.accounts",txn_name="deposit"} 199
isowatch_anomalies{kind="write-skew",table="public.doctors",txn_name="leave"} 1
isowatch_decode_errors 0
isowatch_issues 2
isowatch_last_anomaly_timestamp_seconds{kind="lost-update",table="public.accounts",txn_name="deposit"} 1.79809712e+09
isowatch_last_anomaly_timestamp_seconds{kind="write-skew",table="public.doctors",txn_name="leave"} 1.79809712e+09
isowatch_last_lost_write_timestamp_seconds{table="public.accounts"} 1.798097125e+09
isowatch_lost_writes{table="public.accounts"} 183
isowatch_transactions 202
isowatch_window_transactions 202
```

[Spans and metrics](reference/spans-and-metrics.md#metrics) lists all of them.

## The alert rules

| Alert | What it means | What to do |
|---|---|---|
| `IsoWatchLostWrites` | your app lost data in the last 15 minutes. It names the table | [fix the bug](recipes/fix-a-race.md), or [protect the code](concepts/protection.md) until you do |
| `IsoWatchAnomaly` | two requests clashed in the last 10 minutes | search your tracing tool for `isowatch.anomaly`. It holds the SQL and the fix |
| `IsoWatchSeesNoTransactions` | no records arrive any more | check that your apps still send to this collector |
| `IsoWatchDecodeErrors` | records arrive, but cannot be read | the apps may use a newer IsoWatch than the collector. Upgrade the collector |
| `IsoWatchNotificationsDropped` | Slack messages or protected names were lost | check that the collector can reach Slack and the database |

Always keep `IsoWatchSeesNoTransactions` on. Without it, a broken setup looks like good news.

The first two alerts also work the first time a bug happens. For this, they need collector 0.1.1 or newer.

!!! note "If you write your own rules"

    A rule like `increase(isowatch_anomalies[10m]) > 0` misses the first time. A counter appears together with the first problem, so
    Prometheus has no older number to compare it with. Ask when the last problem happened instead:

    ```promql
    time() - isowatch_last_anomaly_timestamp_seconds < 600
    ```

If an alert is not a problem for you, [ignore](concepts/anomalies.md#ignore-what-you-accept) the table or the name.

## Without Prometheus

- **Slack.** The collector can [send a message](collector.md#webhook) for each new issue.
- **Your tracing tool.** Many tools can alert on spans, such as Grafana Tempo, SigNoz, Honeycomb and Datadog. Use spans with the name
  `isowatch.anomaly` and `isowatch.issue.new = true`.
