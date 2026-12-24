# Install IsoWatch

!!! abstract "In short"

    A Go app gets a **library**. An app in any other language gets a **proxy**. Both can
    check for races on their own. Add the **collector** when you have more than one replica
    or service. You need PostgreSQL 18.

## Pick what to install

```mermaid
flowchart TB
    Q(["Is the app<br/>written in Go?"]):::pg
    L["Go library<br/>inside your app"]:::iw
    P["Proxy<br/>in front of PostgreSQL"]:::iw
    M(["More than one replica,<br/>service or proxy?"]):::pg
    C["Add one collector<br/>it checks them all"]:::iw
    N["Nothing more<br/>it checks by itself"]:::ok
    Q -->|yes| L --> M
    Q -->|no| P --> M
    M -->|yes| C
    M -->|no| N
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

| Part | What it does | How you get it |
|---|---|---|
| [Go library](#the-go-library) | records what each transaction of your app read and wrote | `go get` |
| [Proxy](#the-proxy) | does the same for any language, between the app and PostgreSQL | Docker image, `go install`, source |
| [Collector](#the-collector) | checks the transactions of all apps together, sends alerts and metrics | Docker image, binary, source, or a part of your own collector |

Want to see it work before you install anything? The [Quickstart](quickstart.md) runs a demo.

## What you need

| | Library | Proxy | Collector |
|---|---|---|---|
| **PostgreSQL 18 or newer** | yes | yes | not itself |
| **Go 1.26 or newer** | yes | only to build it | only to build it |
| **A C compiler**, such as `gcc` | yes | only to build it | no |
| **Your app** | pgx v5 or `database/sql` | any language | sends to it with the library or the proxy |

- **Why PostgreSQL 18?** IsoWatch asks each write which row version it replaced, with
  `RETURNING old.xmin`. Older versions do not have that. For [tests](testing.md), only the
  test database has to be 18.
- **Which Go drivers?** [pgx v5](https://github.com/jackc/pgx), or `database/sql` with
  pgx's stdlib driver or lib/pq. That includes GORM and sqlx.

??? note "Why a C compiler?"

    IsoWatch reads SQL with PostgreSQL's own parser
    ([pg_query_go](https://github.com/pganalyze/pg_query_go)), which is C code. So the library
    and the proxy need cgo. A build with `CGO_ENABLED=0` fails with
    `undefined: pg_query.Parse`.

    The first build compiles the parser and takes about a minute. Later builds are cached.
    The collector is pure Go and needs none of this.

## The Go library

```bash
go get github.com/DCchoudhury15/isowatch/capture@latest
```

Then follow [Add IsoWatch to a Go app](adopting.md). It takes a few lines of code.

## The proxy

=== "Docker image"

    ```bash
    export PGPASSWORD=...          # the password of the -dsn user
    docker run --rm -p 6432:6432 -p 9187:9187 -e PGPASSWORD \
      -e ISOWATCH_DSN='postgres://isowatch@db.internal:5432/app' \
      ghcr.io/dcchoudhury15/isowatch-proxy:latest \
      -upstream db.internal:5432 -watch-all -http :9187
    ```

    Apps connect to port 6432. Port 9187 shows the counters.

=== "go install"

    ```bash
    go install github.com/DCchoudhury15/isowatch/cmd/isowatch-proxy@latest
    ```

    It needs a C compiler to build, like the library.

=== "From source"

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make proxy         # build/isowatch-proxy

    # or the image
    docker build -f docker/proxy.Dockerfile -t isowatch-proxy .
    ```

[The proxy](proxy.md) shows how to start it and how to connect your app.

## The collector

It is an OpenTelemetry Collector with the IsoWatch processor in it. **Run one copy**, not
several: one checker [has to see every transaction](collector.md#run-one-checker-see-every-transaction).

=== "Docker image"

    ```bash
    docker run --rm -p 4317:4317 -p 4318:4318 -p 8888:8888 -p 13133:13133 \
      ghcr.io/dcchoudhury15/isowatch-collector:latest
    ```

    The config in the image checks the transactions and prints each alert to the log. To send
    alerts on to your tracing tool, or to turn on the webhook or protection, mount your own
    file over it:

    ```bash
    docker run --rm -p 4318:4318 -p 8888:8888 -p 13133:13133 \
      -v "$PWD/config.yaml:/etc/isowatch/config.yaml:ro" \
      -e ISOWATCH_WEBHOOK_URL \
      ghcr.io/dcchoudhury15/isowatch-collector:0.1.0
    ```

=== "Binary"

    Each [release](https://github.com/DCchoudhury15/isowatch/releases) has the collector for
    Linux and macOS, on amd64 and arm64.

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

    The archive has the binary, the license and an example config with comments.

    ??? note "macOS blocks the file"

        The binaries are not signed for macOS. A file you downloaded with a browser may be
        blocked. `xattr -d com.apple.quarantine isowatch-collector` allows it to run. Files
        downloaded with `curl` are not blocked.

=== "Kubernetes"

    ```yaml title="part of a Deployment"
    spec:
      replicas: 1            # one checker sees everything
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
    make collector     # collector/build/isowatch-collector

    # or the image
    docker build -f docker/collector.Dockerfile -t isowatch-collector .
    ```

    `make help` lists the other tasks, such as the tests and the demo.

=== "In your own collector"

    If you already build a collector with the
    [OpenTelemetry Collector Builder](https://opentelemetry.io/docs/collector/custom-collector/)
    (ocb), add the processor to your builder config:

    ```yaml title="builder-config.yaml"
    processors:
      - gomod: github.com/DCchoudhury15/isowatch/processor/isowatchprocessor v0.1.0
    ```

    IsoWatch is built and tested with collector components v0.162.0 (v1.68.0 for the stable
    modules). Use the same versions, or expect to fix version conflicts. Then put `isowatch`
    first in your traces pipeline, before `batch` and any sampling.

The ports of the image:

| Port | What it is for |
|---|---|
| 4317 | transactions from your apps, as OTLP over gRPC |
| 4318 | the same over HTTP. `capture.NewOTLPSink` and the proxy use this one |
| 8888 | the `isowatch_*` metrics for Prometheus, at `/metrics`. See [Metrics and alerts](alerts.md) |
| 13133 | health check. `GET /` returns 200 when the collector is ready |

??? note "Write your own config"

    Start from [collector/config.yaml](../collector/config.yaml), which lists every option. It
    does not open ports 8888 and 13133 to other machines. If you want those, copy the
    `health_check` extension and the `metrics` part of `service.telemetry` from the config of
    the image ([docker/collector-config.yaml](../docker/collector-config.yaml)).

    Put secrets in environment variables and use `${env:NAME}` in the file.

## Check that it works

=== "Library"

    Run a few requests, then print the report:

    ```go
    fmt.Print(mon.CoverageReport())
    ```

    The first line says how many statements IsoWatch followed, for example
    `isowatch: tracked 86% of statements on watched tables (80 of 92)`.

=== "Proxy"

    Send a few requests through the proxy, then:

    ```bash
    curl -s localhost:9187/stats
    ```

    `Tracked` counts the statements IsoWatch followed. `Desyncs` must be 0.

=== "Collector"

    ```bash
    curl -s localhost:13133
    curl -s localhost:8888/metrics | grep isowatch
    ```

    The first answers `"status":"Server available"`. In the second, `isowatch_transactions`
    appears and grows as soon as an app sends its first transaction.

## Versions and images

- The library, the processor and the images of one release have the same version.
  The [Changelog](changelog.md) lists what changed.
- Image tags: one per release (`0.1.0`), and `latest` for the newest release that is not a
  pre-release. **Use a fixed version in production.**
- Both images run on linux/amd64 and linux/arm64.
- They are built on distroless, run as user 65532 (not root) and have no shell. So the
  collector image has no Docker `HEALTHCHECK`: point the HTTP check of your platform at
  port 13133.

## Where to go next

<div class="iw-next" markdown>
[Add IsoWatch to a Go app <span>Wrap the pool, see what it can follow</span>](adopting.md)
[Watch any app through the proxy <span>Change the connection string</span>](proxy.md)
[Run the collector <span>One checker for many apps</span>](collector.md)
[Use it in tests first <span>Only the test database needs PostgreSQL 18</span>](testing.md)
</div>
