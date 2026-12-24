# Install

What you install depends on your app:

| Your app | Install |
|---|---|
| Go | the [Go library](#go-library) |
| any other language | the [proxy](#proxy) |
| several servers or services | also the [collector](#collector) |

You need **PostgreSQL 18 or newer**. Every change is tested with 18 and 19. For [tests](testing.md), only the test database
has to be this new.

## Go library

You need Go 1.26 and a C compiler, such as `gcc`.

```bash
go get github.com/DCchoudhury15/isowatch/capture@latest
```

It works with [pgx v5](https://github.com/jackc/pgx) and with `database/sql` (pgx's driver or `lib/pq`). GORM and
sqlx use `database/sql`, so they work too.

Next: [Go apps](adopting.md).

??? note "Why do I need a C compiler?"

    IsoWatch reads SQL with PostgreSQL's own parser, which is written in C. The first build takes about a
    minute. After that it is cached.

    If you build with `CGO_ENABLED=0`, you get the error `undefined: pg_query.Parse`.

## Proxy

=== "Docker"

    ```bash
    export PGPASSWORD=...
    docker run --rm -p 6432:6432 -p 9187:9187 -e PGPASSWORD \
      -e ISOWATCH_DSN='postgres://isowatch@db.internal:5432/app' \
      ghcr.io/dcchoudhury15/isowatch-proxy:latest \
      -upstream db.internal:5432 -watch-all -http :9187
    ```

    Your app connects to port 6432. Port 9187 shows the numbers.

=== "go install"

    You need Go 1.26 and a C compiler.

    ```bash
    go install github.com/DCchoudhury15/isowatch/cmd/isowatch-proxy@latest
    ```

=== "From source"

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make proxy
    ```

    The program is then in `build/isowatch-proxy`.

Next: [Any other language](proxy.md).

## Collector

The collector checks the records of all your apps in one place. Run **one** copy of it.

=== "Docker"

    ```bash
    docker run --rm -p 4317:4317 -p 4318:4318 -p 8888:8888 -p 13133:13133 \
      ghcr.io/dcchoudhury15/isowatch-collector:latest
    ```

    It writes each alert to its log. To use your own settings, add your file:

    ```bash
    docker run --rm -p 4318:4318 -p 8888:8888 -p 13133:13133 \
      -v "$PWD/config.yaml:/etc/isowatch/config.yaml:ro" \
      ghcr.io/dcchoudhury15/isowatch-collector:0.1.0
    ```

=== "Download"

    There is a [release](https://github.com/DCchoudhury15/isowatch/releases) for Linux and macOS (amd64 and arm64).

    ```bash
    v=0.1.0
    base=https://github.com/DCchoudhury15/isowatch/releases/download/v$v
    curl -LO "$base/isowatch-collector_${v}_linux_amd64.tar.gz"
    curl -LO "$base/checksums.txt"
    sha256sum --ignore-missing -c checksums.txt
    tar -xzf "isowatch-collector_${v}_linux_amd64.tar.gz"
    cd "isowatch-collector_${v}_linux_amd64"
    ./isowatch-collector --config config.yaml
    ```

    If macOS blocks a file that you downloaded with a browser, run
    `xattr -d com.apple.quarantine isowatch-collector`.

=== "Kubernetes"

    ```yaml title="part of a Deployment"
    spec:
      replicas: 1            # only one copy
      strategy:
        type: Recreate       # never two copies during an update
      template:
        spec:
          containers:
            - name: isowatch-collector
              image: ghcr.io/dcchoudhury15/isowatch-collector:0.1.0
              ports:
                - containerPort: 4318
                - containerPort: 8888
                - containerPort: 13133
              readinessProbe:
                httpGet:
                  path: /
                  port: 13133
              livenessProbe:
                httpGet:
                  path: /
                  port: 13133
    ```

=== "From source"

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make collector
    ```

    The program is then in `collector/build/isowatch-collector`.

=== "In your own collector"

    If you build your own OpenTelemetry Collector with
    [ocb](https://opentelemetry.io/docs/collector/custom-collector/), add the IsoWatch processor:

    ```yaml title="builder-config.yaml"
    processors:
      - gomod: github.com/DCchoudhury15/isowatch/processor/isowatchprocessor v0.1.0
    ```

    It is tested with collector components v0.162.0. Put `isowatch` first in your traces pipeline.

The ports:

| Port | Used for |
|---|---|
| 4318 | records from your apps, over HTTP. The library and the proxy use this one |
| 4317 | records from your apps, over gRPC |
| 8888 | [metrics](alerts.md) for Prometheus, at `/metrics` |
| 13133 | health check. It answers 200 when the collector is ready |

Next: [The collector](collector.md).

## Check that it works

=== "Library"

    Send a few requests to your app. Then print the report:

    ```go
    fmt.Print(mon.CoverageReport())
    ```

    It starts with a line like `isowatch: tracked 86% of statements on watched tables (80 of 92)`.

=== "Proxy"

    ```bash
    curl -s localhost:9187/stats
    ```

    `Tracked` should go up when your app runs SQL. `Desyncs` should be 0.

=== "Collector"

    ```bash
    curl -s localhost:13133
    curl -s localhost:8888/metrics | grep isowatch
    ```

    The first one says `Server available`. In the second, `isowatch_transactions` appears when the first
    record arrives.

## Versions

- Use a fixed version such as `0.1.0` in production, not `latest`.
- The library, the proxy and the collector of one release have the same version number. See the
  [changelog](changelog.md).
- The images run on amd64 and arm64. They do not run as root, and they have no shell.
