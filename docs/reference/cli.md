# Commands and flags

!!! abstract "In short"

    The flags of `isowatch-proxy`, the `make` targets of the repository, and the commands of the demo
    bank. The options of the Go library and the collector are in [Configuration](configuration.md).

## The proxy

```bash
isowatch-proxy -upstream db:5432 -dsn postgres://isowatch@db:5432/app -tables accounts,orders
```

Every flag in the next four tables can also be set with an environment variable. The name is `ISOWATCH_` and
the flag in capital letters, with `_` in place of `-`. For example, `-group-by` is `ISOWATCH_GROUP_BY`.

If both are set, the flag wins. For a switch like `-watch-all`, set the variable to `true` or `1`.

### Connections

| Flag&nbsp;and&nbsp;default | Meaning |
|---|---|
| `-upstream`<br>required | The PostgreSQL server, as `host:port` |
| `-dsn`<br>required | Connection string, used once at the start to read the structure of the watched tables |
| `-listen`<br>default: `:6432` | The address your apps connect to |
| `-http`<br>off | The address for `/coverage` and `/stats`, like `:9187` |

### What is watched

| Flag&nbsp;and&nbsp;default | Meaning |
|---|---|
| `-tables`<br>no default | The tables to watch, with commas, like `accounts,billing.ledger` |
| `-watch-all`<br>off | Watch every table with a primary key |
| `-exclude`<br>no default | Never watch these: `schema.table`, `table` or `schema.*`, with commas |
| `-keys`<br>default: `hash` | `hash` stores a hash of each primary key. `raw` stores the value |
| `-source`<br>default: the system identifier of the cluster | The name of this PostgreSQL cluster. Set it when clusters are [copies of each other](../production.md#3-several-databases) |

You need `-tables` or `-watch-all`.

### Where the results go

| Flag&nbsp;and&nbsp;default | Meaning |
|---|---|
| `-sink`<br>default: `log` | `log` checks inside the proxy and logs each anomaly. `otlp` sends the transactions to an IsoWatch [collector](../collector.md) |
| `-group-by`<br>default: `transaction` | Only for `-sink log`. `trace` checks whole requests |
| `-otlp-endpoint`<br>default: see below | Only for `-sink otlp`. `host:port` of the collector |
| `-otlp-insecure`<br>off | Only for `-sink otlp`. Use HTTP in place of HTTPS |

Without `-otlp-endpoint`, the proxy uses `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, then
`OTEL_EXPORTER_OTLP_ENDPOINT`, then `localhost:4318`. It compresses what it sends.

### TLS flags

| Flag&nbsp;and&nbsp;default | Meaning |
|---|---|
| `-tls-cert`<br>no default | Certificate file (PEM) for clients that connect with TLS. It is read again when it changes |
| `-tls-key`<br>no default | The key file for `-tls-cert`. The two go together |
| `-tls-require`<br>off | Refuse clients without TLS. Needs `-tls-cert` |
| `-upstream-sslmode`<br>default: `disable` | TLS to PostgreSQL: `disable`, `prefer`, `require`, `verify-ca` or `verify-full` |
| `-upstream-sslrootcert`<br>default: the CAs of the system | CA file (PEM) to check the certificate of PostgreSQL. With `require`, a CA file means the check of `verify-ca` |
| `-upstream-sslcert`<br>no default | Client certificate, if PostgreSQL asks for one |
| `-upstream-sslkey`<br>no default | The key file for `-upstream-sslcert`. The two go together |

The last three need an `-upstream-sslmode` other than `disable`. [TLS](../proxy.md#tls) explains the modes.

### Other flags

| Flag | Meaning |
|---|---|
| `-version` | Print the version and stop |
| `-h` | Print all flags |

### The HTTP pages

They need `-http`. They hold no values from your data, but they show your queries, so do not open them to
the public.

| Address | What you get |
|---|---|
| `/stats` | counters, as JSON |
| `/coverage` | which statements were followed and which were not, as JSON |
| `/coverage?format=text` | the same as text |

`/stats` with `-sink otlp`, after three updates:

```json
{
  "capture": {"Committed": 3, "Retried": 0, "Protected": null, "Tracked": 3,
              "Untracked": 0, "Reasons": {}, "ReadsCut": 0},
  "proxy": {"Connections": 3, "Active": 0, "Desyncs": 0},
  "sink": {"Queued": 0, "Sent": 3, "Dropped": 0, "Failed": 0}
}
```

With `-sink log` there is no `sink`. In its place you get `lost_writes`, a number.

| Field | Meaning |
|---|---|
| `Committed` | transactions that were checked or sent |
| `Tracked`, `Untracked` | statements that were followed, and statements that ran unchanged |
| `Reasons` | why statements ran unchanged |
| `ReadsCut` | transactions that read more than 10,000 rows. Only the first 10,000 were recorded |
| `Active` | connections open now |
| `Desyncs` | connections the proxy closed because it lost track of the protocol. It should be 0 |

`Retried` and `Protected` belong to protection, which the proxy does not do.

### How it stops

| Event | What happens |
|---|---|
| `SIGTERM` or Ctrl+C | It takes no new connections and waits up to 10 seconds for the open ones. With `-sink otlp` it then sends what is waiting, for up to 5 seconds. Exit code 0 |
| A wrong or missing flag | It prints the reason. Exit code 2 |
| An error, for example a table that does not exist | It logs the reason. Exit code 1 |

## Make targets

Run them in the root of a clone of the repository. `make help` prints this list.

| Target | What it does | Needs |
|---|---|---|
| `make db` | starts PostgreSQL 18 in Docker, in a container called `isowatch-pg` | Docker |
| `make db-stop` | stops it and removes it with its data | Docker |
| `make proxy` | builds the proxy into `build/isowatch-proxy` | Go, C compiler |
| `make collector` | builds the collector into `collector/build` | Go, C compiler |
| `make demo-up` | starts PostgreSQL, Jaeger, the collector and the demo bank | Docker |
| `make demo-load` | sends traffic to the demo. `MODE=-safe` uses the fixed code, `MODE=-auto` the protected code | `make demo-up` |
| `make demo-down` | stops the demo and removes its data | Docker |
| `make test` | runs the unit tests, without a database | Go, C compiler |
| `make test-db` | runs all tests, also those that need PostgreSQL | `make db` |
| `make test-alerts` | checks and tests the Prometheus alert rules | Docker |
| `make clean` | removes what was built | |

These variables change them, for example `make db PG_PORT=5433`:

| Variable | Default | Used by |
|---|---|---|
| `PG_PORT` | `55432` | `db`, `test-db` |
| `TEST_DSN` | `postgres://postgres:postgres@localhost:55432/postgres`, with your `PG_PORT` | `test-db` |
| `VERSION` | `0.0.0-dev` | `proxy`, `collector` |
| `BUILDER` | `builder` in the `bin` folder of your `GOPATH` | `collector`. It is installed if it is missing |
| `PROMETHEUS_IMAGE` | `prom/prometheus:v3.5.0` | `test-alerts` |

??? note "Variables of the project's own tests"

    | Variable | Meaning |
    |---|---|
    | `ISOWATCH_TEST_DSN` | The database for the tests. Without it, tests that need PostgreSQL are skipped |
    | `ISOWATCH_TEST_PGBOUNCER` | The path of `pgbouncer`. With it, the proxy is also tested with PgBouncer on both sides |

## The demo bank

A small HTTP service with two bugs, and the fixed code next to them. The [quickstart](../quickstart.md) uses it.
Run it from `examples/bank`.

### serve

```bash
go run . serve
```

| Flag,&nbsp;with&nbsp;its&nbsp;default | Meaning |
|---|---|
| `-dsn` | The PostgreSQL 18 database. The default is the variable `DATABASE_URL`, or `postgres://postgres:postgres@localhost:55432/postgres`. The tables are made at the start |
| `-addr :8090` | The address of the service |
| `-mode embedded` | `embedded` checks inside the service. `otlp` sends to a collector. `both` does both |
| `-otlp localhost:4318` | The collector, for `otlp` and `both` |
| `-race-window 5ms` | The pause between the read and the write. It makes the races easy to see |

### load

```bash
go run . load
```

| Flag,&nbsp;with&nbsp;its&nbsp;default | Meaning |
|---|---|
| `-url http://localhost:8090` | The service |
| `-requests 200` | How many deposits to send |
| `-workers 20` | How many at the same time |
| `-safe`, off | Use the fixed code |
| `-auto`, off | Use the code with the bug, protected by IsoWatch after the first race. Not together with `-safe` |

### Endpoints

| Address | What it does |
|---|---|
| `POST /deposit` | reads the balance, adds, writes it back: a [lost update](../concepts/lost-update.md) |
| `POST /deposit-safe` | the same with `FOR UPDATE` |
| `POST /deposit-auto` | the code with the bug, protected after the first race |
| `POST /leave` | a doctor leaves if another one is on call: a [write skew](../concepts/write-skew.md) |
| `POST /leave-safe` | the same at SERIALIZABLE, with a retry |
| `POST /leave-auto` | the code with the bug, protected after the first race |
| `GET /state` | balances, doctors on call, and the counters of IsoWatch |
| `POST /reset` | puts the data back |

## Where to go next

<div class="iw-next" markdown>
[The proxy <span>How to run it and what it cannot do</span>](../proxy.md)
[Configuration <span>The library, the collector, the tests</span>](configuration.md)
[Quickstart <span>The demo bank, step by step</span>](../quickstart.md)
</div>
