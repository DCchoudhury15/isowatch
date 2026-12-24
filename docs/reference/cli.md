# Commands

The flags of the proxy, the `make` commands of the repository, and the commands of the demo.

## The proxy

```bash
isowatch-proxy -upstream db:5432 -dsn postgres://isowatch@db:5432/app -tables accounts,orders
```

You can also set each flag with an environment variable. Write `ISOWATCH_` and the flag in capital letters. For example, `-group-by` is
`ISOWATCH_GROUP_BY`. If you set both, the flag wins.

### Connections

| Flag | Default | What it is |
|---|---|---|
| `-upstream` | required | the PostgreSQL server, as `host:port` |
| `-dsn` | required | a connection that is used once, at the start, to look up your tables |
| `-listen` | `:6432` | the address for your apps |
| `-http` | off | the address for the [numbers](#the-http-pages), like `:9187` |

### Tables

You need `-tables` or `-watch-all`.

| Flag | Default | What it is |
|---|---|---|
| `-tables` | none | the tables to watch, with commas |
| `-watch-all` | off | watch every table with a primary key |
| `-exclude` | none | tables to leave out: `schema.table`, `table` or `schema.*`, with commas |
| `-keys` | `hash` | `raw` shows real primary keys in alerts |
| `-source` | set by PostgreSQL | the name of this database server. Set it if one is a [copy of another](../production.md#3-several-databases) |

### Where the results go

| Flag | Default | What it is |
|---|---|---|
| `-sink` | `log` | `log` checks in the proxy and writes alerts to the log. `otlp` sends everything to a [collector](../collector.md) |
| `-group-by` | `transaction` | `trace` checks whole requests. Only with `-sink log` |
| `-otlp-endpoint` | `localhost:4318` | `host:port` of the collector. Only with `-sink otlp` |
| `-otlp-insecure` | off | HTTP without encryption. Only with `-sink otlp` |

Without `-otlp-endpoint`, the proxy looks at `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` and `OTEL_EXPORTER_OTLP_ENDPOINT` first.

### Encryption

| Flag | Default | What it is |
|---|---|---|
| `-tls-cert`, `-tls-key` | none | the certificate and the key for connections from your apps |
| `-tls-require` | off | refuse apps without encryption |
| `-upstream-sslmode` | `disable` | encryption to PostgreSQL: `disable`, `prefer`, `require`, `verify-ca` or `verify-full` |
| `-upstream-sslrootcert` | from the system | the CA file to check PostgreSQL |
| `-upstream-sslcert`, `-upstream-sslkey` | none | a client certificate and its key, if PostgreSQL asks for one |

[Encryption](../proxy.md#tls) shows how to use them.

### Other flags

| Flag | What it does |
|---|---|
| `-version` | prints the version |
| `-h` | prints all flags |

### The HTTP pages

Turn them on with `-http`. They show your SQL, so do not put them on a public port.

| Address | What you get |
|---|---|
| `/stats` | the numbers, as JSON |
| `/coverage` | which SQL was followed, as JSON |
| `/coverage?format=text` | the same as text |

The numbers in `/stats`:

| Number | Meaning |
|---|---|
| `Committed` | transactions that were checked or sent |
| `Tracked`, `Untracked` | statements that were followed, or not |
| `Reasons` | why statements were not followed |
| `ReadsCut` | transactions that read more than 10,000 rows |
| `Connections`, `Active` | connections so far, and open now |
| `Desyncs` | connections that the proxy closed because an answer looked wrong. It should be 0 |
| `lost_writes` | lost writes so far. Only with `-sink log` |
| `Queued`, `Sent`, `Dropped`, `Failed` | records on the way to the collector. Only with `-sink otlp` |

`Retried` and `Protected` are also there, but they belong to the library. The proxy does not protect.

### Stopping

After SIGTERM or Ctrl+C, the proxy takes no new connections. It waits up to 10 seconds for the open ones.

| Exit code | Meaning |
|---|---|
| 0 | stopped normally |
| 1 | an error, for example a table that does not exist |
| 2 | a wrong or missing flag |

## Make commands

Run these in a clone of the repository.

| Command | What it does |
|---|---|
| `make demo-up` | starts the demo: PostgreSQL, Jaeger, the collector and the bank |
| `make demo-load` | sends requests to the demo. `MODE=-safe` uses the fixed code, `MODE=-auto` the protected code |
| `make demo-down` | stops the demo and deletes its data |
| `make db` | starts PostgreSQL 18 in Docker |
| `make db-stop` | stops it and deletes its data |
| `make proxy` | builds the proxy |
| `make collector` | builds the collector |
| `make test` | runs the tests that need no database |
| `make test-db` | runs all tests. Run `make db` first |
| `make test-alerts` | tests the Prometheus rules |
| `make vuln` | looks for known security problems in Go and in all packages |
| `make clean` | deletes what was built |

You can change these with variables, for example `make db PG_PORT=5433`:

| Variable | Default | Used by |
|---|---|---|
| `PG_PORT` | `55432` | `db`, `test-db` |
| `TEST_DSN` | the database from `make db` | `test-db` |
| `VERSION` | `0.0.0-dev` | `proxy`, `collector` |
| `BUILDER` | the right version, with `go run` | `collector` |
| `PROMETHEUS_IMAGE` | `prom/prometheus:v3.5.0` | `test-alerts` |

??? note "Variables for the project's own tests"

    | Variable | Meaning |
    |---|---|
    | `ISOWATCH_TEST_DSN` | the test database. Without it, tests that need PostgreSQL are skipped |
    | `ISOWATCH_TEST_PGBOUNCER` | the path of `pgbouncer`. With it, the proxy is also tested with PgBouncer |

## The demo

The demo is a small bank with two bugs. The [quickstart](../quickstart.md) uses it. Run it in `examples/bank`.

**`go run . serve`** starts the bank:

| Flag | Default | What it is |
|---|---|---|
| `-dsn` | `DATABASE_URL`, or the database from `make db` | the database. The tables are created at the start |
| `-addr` | `:8090` | the address of the bank |
| `-mode` | `embedded` | `embedded` checks in the bank. `otlp` sends to a collector. `both` does both |
| `-otlp` | `localhost:4318` | the collector |
| `-race-window` | `5ms` | a pause between the read and the save, so the bug is easy to see |

**`go run . load`** sends requests to it:

| Flag | Default | What it is |
|---|---|---|
| `-url` | `http://localhost:8090` | the address of the bank |
| `-requests` | `200` | how many deposits |
| `-workers` | `20` | how many at once |
| `-safe` | off | use the fixed code |
| `-auto` | off | use the code with the bug, and protect it after the first alert |

The addresses of the bank:

| Address | What it does |
|---|---|
| `POST /deposit` | has a [lost update](../concepts/lost-update.md) |
| `POST /leave` | has a [write skew](../concepts/write-skew.md) |
| `POST /deposit-safe`, `/leave-safe` | the fixed code |
| `POST /deposit-auto`, `/leave-auto` | the code with the bug, protected after the first alert |
| `GET /state` | the balances, the doctors and the numbers of IsoWatch |
| `POST /reset` | puts the data back |
