# The collector

The collector is a separate program. It gets the records from all your apps and checks them together. Then it sends alerts, metrics and
Slack messages.

It is an OpenTelemetry Collector with the IsoWatch part built in. Run **one** copy of it.

```mermaid
flowchart LR
    A["App 1"] --> C["IsoWatch<br/>collector"]
    B["App 2"] --> C
    P["Proxy"] --> C
    C --> T["Tracing tool"]
    C --> M["Prometheus"]
    C --> S["Slack"]
```

## 1. Write a config file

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

This small config writes each alert to the log. [collector/config.yaml](../collector/config.yaml) is an example with every option.

## 2. Start it

=== "Docker"

    ```bash
    docker run --rm -p 4318:4318 \
      -v "$PWD/config.yaml:/etc/isowatch/config.yaml:ro" \
      ghcr.io/dcchoudhury15/isowatch-collector:0.1.1
    ```

=== "Without Docker"

    ```bash
    ./isowatch-collector --config config.yaml
    ```

[Install](install.md#collector) shows other ways, such as Kubernetes.

## 3. Connect your apps

- **Go apps:** use [`NewOTLPSink`](production.md#1-send-every-transaction-even-when-you-sample) with port 4318.
- **The proxy:** add `-sink otlp -otlp-endpoint otel-collector:4318`.

When data is lost, the log shows a line with `isolation anomaly`.

## 4. Send alerts to your tracing tool

Add an exporter with the address of your tool, for example Tempo or Jaeger:

```yaml
exporters:
  otlp_grpc/backend:
    endpoint: tempo:4317
    tls:
      insecure: true
```

Then add it to the pipeline: `exporters: [debug, otlp_grpc/backend]`. In older collectors, this exporter is called `otlp`.

An alert is a span with the name `isowatch.anomaly`, inside the trace of the request.

## Run only one copy { #run-one-checker-see-every-transaction }

The two requests of one problem can come from two servers. If you run two collectors, each one sees only a part, and problems are missed.

- Point every app to the same collector.
- Put `isowatch` first in the pipeline, before `batch` and any sampling.
- After a restart, the collector starts empty. A problem that began before the restart can be missed.

??? note "You already have a collector"

    You can keep it. Add a second pipeline that passes only the IsoWatch records to the IsoWatch collector:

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

    The IsoWatch collector must then also listen on port 4317 (gRPC).

    We tested this with 10% sampling in the normal pipeline. All 202 records still reached IsoWatch.

    This helps only if the sampling is in the collector. If your app itself samples, use `NewOTLPSink` in the app.

## Settings you may want to change

```yaml title="config.yaml"
processors:
  isowatch:
    window: 2m
    group_by: trace
    ignore_tables: [page_views]
    ignore_names: [heartbeat]
```

| Setting | What it does |
|---|---|
| `window` | how long a transaction is kept. The default is 2 minutes. It must be longer than your longest transaction |
| `group_by: trace` | checks whole requests. You need it if your code reads and saves [without a transaction](adopting.md#one-request-two-statements) |
| `ignore_tables`, `ignore_names` | problems that are [fine for you](concepts/anomalies.md#ignore-what-you-accept) |

[Settings](reference/configuration.md#the-collector) lists all of them.

## One bug, one report { #issues-one-bug-one-report }

The same bug can happen thousands of times. The collector puts these together as one **issue**. You get one alert the first time, and then
at most one per minute with the count so far.

If you want an alert every time, set `report: every`. The metrics always count every time.

## Slack messages { #webhook }

The collector can send a message for each new issue:

```yaml
processors:
  isowatch:
    webhook:
      url: ${env:ISOWATCH_WEBHOOK_URL}
```

This works with the incoming webhooks of Slack, Mattermost and Rocket.Chat. It also works with any address that accepts JSON.
[See the message](reference/spans-and-metrics.md#the-webhook-message)

- Set `repeat: true` to also get the count when it happens again.
- If the address is down, the collector does not wait. It drops messages after 100 are waiting.
- The address is never written to the log.

## Protection from the collector

The collector can turn on [protection](concepts/protection.md) for all your servers. When it finds a problem, it writes the names into a table.
Your apps read this table every 5 seconds.

1. Turn it on in the collector:

    ```yaml
    processors:
      isowatch:
        protection:
          dsn: ${env:ISOWATCH_PROTECTION_DSN}
          table: isowatch_protected
          duration: 24h   # optional. 0, the default, keeps names until deleted
    ```

2. Set `ProtectionStore` in your apps. [Here is the code](production.md#2-share-protection-across-replicas). They must use the Go library.
3. Give the database user the [rights it needs](production.md#the-table).

With `duration: 24h`, protection ends 24 hours after the last alert. Without it, a name stays until you delete it. If you delete it and the bug is
still there, the collector does not add the name again until it restarts.

A transaction **without a name** cannot be protected.

## How much one collector can do

| | |
|---|---|
| **Speed** | about 330,000 transactions per second on one CPU core |
| **Memory** | about 930 bytes for each transaction in the window |

Example: 10,000 transactions per second with a window of 2 minutes need about 1.1 GB. Set `GOMEMLIMIT` to about 80% of the memory you give it.

??? note "If one collector is not enough"

    Use one collector for each PostgreSQL server. With `group_by: transaction`, you lose nothing. With `group_by: trace`, problems across two
    databases can be missed.
