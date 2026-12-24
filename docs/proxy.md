# The IsoWatch proxy, for any language

!!! abstract "In short"

    The proxy is a small server that speaks the PostgreSQL protocol. Your app connects to it
    instead of to PostgreSQL. The only change is the connection string. It finds the same
    races as the Go library, in apps written in any language.

## How it fits in

```mermaid
flowchart TB
    X["Your app<br/>any language"]:::pg
    R["isowatch-proxy<br/>port 6432"]:::iw
    D[("PostgreSQL 18")]:::pg
    L["Alerts in the<br/>proxy's own log"]:::pg
    C["IsoWatch<br/>collector"]:::iw
    X -->|same SQL| R -->|SQL with<br/>hidden columns| D
    R -.->|"-sink log<br/>the default"| L
    R -.->|"-sink otlp"| C
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

1. The proxy adds columns with [row versions](concepts/row-versions.md) to statements on
   watched tables.
2. It takes those columns out of the answer. Your app gets exactly the same bytes it would
   get from PostgreSQL. The tests check that, message by message.
3. It checks each committed transaction itself, or sends it to a [collector](collector.md).

| You run | Use |
|---|---|
| one proxy, and nothing else sends to IsoWatch | `-sink log`, the default. The proxy checks everything that goes through it |
| several proxies, or also the Go library somewhere | `-sink otlp` and one collector, so one checker sees everything |

If your app is in Go, use the [library](adopting.md) instead. It can also protect
transactions, and it adds no network hop.

## Run it

Start it next to your database.

=== "Docker image"

    ```bash
    export PGPASSWORD=...          # the password of the -dsn user
    docker run --rm -p 6432:6432 -p 9187:9187 -e PGPASSWORD \
      ghcr.io/dcchoudhury15/isowatch-proxy:latest \
      -upstream db.internal:5432 \
      -dsn 'postgres://isowatch@db.internal:5432/app' \
      -tables accounts,orders \
      -http :9187
    ```

=== "Binary"

    ```bash
    go install github.com/DCchoudhury15/isowatch/cmd/isowatch-proxy@latest

    export PGPASSWORD=...          # the password of the -dsn user
    isowatch-proxy \
      -upstream db.internal:5432 \
      -dsn 'postgres://isowatch@db.internal:5432/app' \
      -tables accounts,orders \
      -http :9187
    ```

    Building it needs Go 1.26 and a C compiler. From a clone of the repository, `make proxy`
    writes `build/isowatch-proxy`.

=== "With a collector"

    ```bash
    export PGPASSWORD=...          # the password of the -dsn user
    isowatch-proxy \
      -upstream db.internal:5432 \
      -dsn 'postgres://isowatch@db.internal:5432/app' \
      -tables accounts,orders \
      -sink otlp -otlp-endpoint otel-collector:4318 -otlp-insecure
    ```

    `-otlp-insecure` means plain HTTP to the collector.

When it is ready, it logs `isowatch-proxy started`, with the tables it watches.

The flags most people need:

| Flag | What it does |
|---|---|
| `-upstream` | your PostgreSQL server, `host:port`. **Required** |
| `-dsn` | a connection string the proxy uses once, at start. **Required.** See below |
| `-tables` | the tables to watch: `accounts,billing.ledger` |
| `-watch-all` | watch every table with a primary key instead. Leave some out with `-exclude` |
| `-listen` | where apps connect. Default `:6432` |
| `-sink` | `log` (default) checks in the proxy, `otlp` sends to a collector |
| `-group-by` | for `-sink log`: `transaction` (default), or `trace` to check whole requests |
| `-http` | an address for `/stats` and `/coverage`. Off when empty. If the address is taken, the proxy does not start |

Every flag also has an environment variable, such as `ISOWATCH_UPSTREAM` for `-upstream`.
[Command line](reference/cli.md#the-proxy) lists them all.

**About `-dsn`.** The proxy connects with it once, to read the watched tables, the default
isolation level and the `search_path`.

- Give the password as `PGPASSWORD`, so it stays out of the command line.
- The user needs no rights on your tables. The proxy only reads their definitions.
- Tables made later are not watched until the proxy restarts. So run your migrations first.
- If your tables are in a schema named like the app's database user, use that user here too.

**To stop it,** send SIGTERM. It takes no new connections and waits up to 10 seconds for open
ones to end.

## Connect your app

Change the host and the port. The user, the password and the database stay the same.

=== "Connection string"

    ```text
    before:  postgres://app@db.internal:5432/app
    after:   postgres://app@proxy-host:6432/app
    ```

    In many apps this is the variable `DATABASE_URL`.

=== "psql"

    ```bash
    psql -h proxy-host -p 6432 -U app app
    ```

=== "Python"

    ```python
    import psycopg

    conn = psycopg.connect("postgresql://app@proxy-host:6432/app")
    ```

=== "Node"

    ```js
    const { Pool } = require('pg')

    const pool = new Pool({ connectionString: 'postgres://app@proxy-host:6432/app' })
    ```

Passwords and SCRAM logins pass through unchanged. The proxy never sees your app's password,
and does not need it.

For Rails and Django, there is a [step by step page](recipes/rails-django.md).

## Names and traces

Without this step everything works, but an alert cannot say which request it came from. The
proxy reads names and trace ids from comments in your SQL, in the
[sqlcommenter](https://google.github.io/sqlcommenter/) format:

```sql
SELECT balance FROM accounts WHERE id = $1
/*traceparent='00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01',route='%2Fdeposit'*/
```

- **`traceparent`** puts the transaction in the trace of your request. Alerts then link to
  the request, and `-group-by trace` works.
- **The name** comes from the first of these that is there: `isowatch_name`, `route`,
  `controller` and `action` together (as `controller#action`), `controller`, `action`.

Names are what you see in alerts, and what `ignore_names` in the collector matches. Use one
name per kind of transaction, not one per request.

Most stacks can add the comments for you:

| Stack | How |
|---|---|
| **Rails 7 and newer** | `config.active_record.query_log_tags_enabled = true`, with tags like `:controller, :action`. For trace ids, add a tag for the current `traceparent` |
| **Django** | the [sqlcommenter middleware](https://google.github.io/sqlcommenter/python/django/), or the OpenTelemetry instrumentation for Django or psycopg with its SQL commenter option on |
| **Spring, Hibernate** | [sqlcommenter for Java](https://google.github.io/sqlcommenter/java/) |
| **Node** | [`@opentelemetry/instrumentation-pg`](https://www.npmjs.com/package/@opentelemetry/instrumentation-pg) with `addSqlCommenterCommentToQueries: true`, or the sqlcommenter packages for Knex and Sequelize |

??? note "What happens to the comments"

    The proxy takes them out before it reads a statement, and puts them back after it changed
    it. So they still reach your database logs. They are never stored in the records IsoWatch
    keeps.

    Both the sqlcommenter form `key='value'` and the `key:value` form of Rails' query log tags
    are read.

## Check that it works

Open `/stats` on the `-http` address (shortened here):

```bash
curl -s localhost:9187/stats
```

```json
{"capture":{"Committed":200,"Tracked":400,"Untracked":200,"Reasons":{"no watched table":200}},
 "lost_writes":183,
 "proxy":{"Connections":20,"Active":0,"Desyncs":0}}
```

This is real output. 20 `psql` sessions each did 10 deposits at the same time: read the
balance, then write it back. The database lost 183 of the 200 deposits, and IsoWatch counted
183.

| Field | What to look for |
|---|---|
| `Tracked` | grows when your app uses a watched table. If it stays 0, the app does not go through the proxy, or `-tables` names other tables |
| `lost_writes` | writes that were overwritten by a transaction that never saw them. Only there with `-sink log` |
| `Desyncs` | must stay 0. [What it means](#is-it-safe-to-put-in-front-of-my-database) |

`/coverage?format=text` shows how many statements on watched tables the proxy could follow,
and lists the others with the reason. It is the same
[report as in the library](adopting.md#4-check-what-isowatch-can-see).

## TLS

The connection has two parts, and each has its own settings.

```mermaid
flowchart TB
    X["App"]:::pg
    R["isowatch-proxy"]:::iw
    D[("PostgreSQL")]:::pg
    X -->|"-tls-cert<br/>-tls-key<br/>-tls-require"| R
    R -->|"-upstream-sslmode<br/>-upstream-sslrootcert"| D
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

=== "App to proxy"

    ```bash
    isowatch-proxy ... -tls-cert server.crt -tls-key server.key -tls-require
    ```

    Apps then connect with TLS as they would to PostgreSQL: `sslmode=require`, `verify-ca` or
    `verify-full`, and also PostgreSQL 17's `sslnegotiation=direct`. For `verify-full`, the
    certificate must name the host the app connects to.

    - `-tls-require` refuses an app that connects without TLS, with the error 28000. That is
      what a PostgreSQL that only allows `hostssl` does.
    - A renewed certificate is used for new connections without a restart. The proxy reads the
      files again when they change.
    - Without `-tls-cert`, an app with `sslmode=prefer` (the default of libpq and pgx) goes on
      without TLS. An app with `sslmode=require` fails.

=== "Proxy to PostgreSQL"

    ```bash
    isowatch-proxy ... -upstream-sslmode verify-full -upstream-sslrootcert ca.crt
    ```

    `-upstream-sslmode` works like libpq's `sslmode`:

    | Value | What it does |
    |---|---|
    | `disable` | no TLS. The default |
    | `prefer` | TLS if the server offers it, otherwise none |
    | `require` | encrypts, but checks nothing. With `-upstream-sslrootcert` it checks the CA |
    | `verify-ca` | also checks that a CA you trust signed the certificate |
    | `verify-full` | also checks that the certificate names the host in `-upstream` |

    Without `-upstream-sslrootcert`, the CAs of the system are used. Cancel requests go the
    same way.

!!! warning "Set sslmode in -dsn too"

    The connection of `-dsn` is a separate one. It does not use `-upstream-sslmode`.

### Logins that fail with TLS on both sides

With TLS on both sides, SCRAM logins fail by default, with
`SCRAM channel binding check failed`. There are two ways out:

- **Give the proxy PostgreSQL's own certificate and key.** Set `-tls-cert` and `-tls-key` to
  the files of `ssl_cert_file` and `ssl_key_file`. For `verify-full` the certificate must then
  also name the host of the proxy. This works even with `channel_binding=require`.
- **Or connect with `channel_binding=disable`.** The login is still SCRAM, and the connection
  is still encrypted.

With TLS on one side only, or with other password methods than SCRAM, there is nothing to do.

??? note "Why this happens"

    With TLS, libpq and pgx tie a SCRAM login to the certificate they see
    (`channel_binding=prefer`). They see the proxy's certificate. PostgreSQL checks its own.
    The two do not match.

    The check exists to catch a server in the middle, and a proxy that ends TLS is one. The
    proxy cannot change the login to make it pass, because the binding is signed with the
    password.

    The proxy helps you see it. It logs a warning at its first TLS connection to PostgreSQL when
    its certificate is not PostgreSQL's. And it adds a hint with the two ways out to the error
    the app gets.

??? note "How this was tested"

    PostgreSQL 18.6 that accepts only TLS logins, the proxy in `verify-full` to it and with
    `-tls-require`, and 20 `psql` clients racing on one row. The database lost 182 updates, the
    proxy counted 182, and there were no errors.

## With PgBouncer

The proxy opens one PostgreSQL connection for each app connection. If you use PgBouncer to
keep that number small, keep it. The proxy works on both sides of it, in session and in
transaction pooling.

| Order | What you change |
|---|---|
| app, **PgBouncer, proxy**, PostgreSQL | PgBouncer's `host` and `port` point at the proxy. The app does not change at all |
| app, **proxy, PgBouncer**, PostgreSQL | the app points at the proxy, and `-upstream` at PgBouncer |

In both cases, point `-dsn` at PostgreSQL itself.

??? note "Two PgBouncer settings to know"

    - **`max_prepared_statements`.** In transaction pooling, a driver that uses prepared
      statements needs it above 0 (PgBouncer 1.21 or newer). That is the same without IsoWatch,
      and the proxy needs nothing more.
    - **`ignore_startup_parameters`.** PgBouncer refuses a connection that sets something it
      does not know at the start, like `options=-c default_transaction_isolation=serializable`.
      If you tell it to ignore that, and it stands between the proxy and PostgreSQL, the proxy
      still sees the setting but PostgreSQL does not. The isolation level in a report is then
      wrong.

The tests that count anomalies and compare results also run with PgBouncer in transaction
pooling, on both sides.

## What it follows

| What | How |
|---|---|
| **Both protocols** | the simple one (psql, many drivers for plain statements) and the extended one (prepared statements, portals, row limits, binary results, pipelining) |
| **Transactions** | statements inside `BEGIN` and `COMMIT`, statements on their own, and pipelines without `BEGIN` |
| **Only real commits** | a transaction is reported when PostgreSQL confirmed the commit. A rollback, a failed `COMMIT` and `PREPARE TRANSACTION` are not reported. `ROLLBACK TO SAVEPOINT` forgets the writes after the savepoint |
| **Isolation level** | from `BEGIN`, `SET TRANSACTION`, the session settings, the startup options, or else the database default |
| **Cancel requests** | they are passed on to PostgreSQL |
| **The end of a connection** | when an app closes, is killed or loses its network, PostgreSQL rolls back and releases locks, as without the proxy |

??? note "More detail for each of these"

    - **Extended protocol.** Named and unnamed statements and portals, `Describe`, row limits,
      and binary and text result formats. Prepared statements that are closed with `Close`,
      `DEALLOCATE` or `DISCARD ALL` are forgotten.
    - **Pipelines without `BEGIN`** are one transaction up to `Sync`, as in PostgreSQL. An error
      in a statement without `BEGIN` means nothing is reported.
    - **Isolation level.** The proxy reads `BEGIN ISOLATION LEVEL ...`, `SET TRANSACTION`,
      `SET default_transaction_isolation`, `SET SESSION CHARACTERISTICS`, and the startup
      parameters (`options=-c default_transaction_isolation=...`). Otherwise it uses the database
      default it read with `-dsn`.

??? note "Connections with another search_path"

    PostgreSQL 18 tells the client its `search_path` whenever it changes, and the proxy listens.
    On a connection with another path than the one the proxy read the tables with, `accounts` may
    mean another table, for example with one schema per tenant.

    There, only statements that name the schema (`public.accounts`) are followed. `/coverage`
    lists the others. When the path is back, they are followed again. Prepared statements made
    earlier are prepared again for the new path, without the app noticing.

    `public` and the default `"$user", public` count as the same path, unless the `-dsn` user
    has a schema of its own.

## What is not supported yet

- **Protection.** The proxy does not switch transactions to SERIALIZABLE and does not retry
  them. Only the Go library does that, also for names the collector picked. Behind the proxy,
  use the alerts to [fix the code](recipes/fix-a-race.md).
- **Several statements in one string**, like `UPDATE a ...; UPDATE b ...`. They are sent on as
  they are, and the transaction they run in is not reported. Some drivers send batches this
  way, for example pgx in simple protocol mode.
- **`COPY`.** It works, but is not followed.
- **Replication connections.** Connect those to PostgreSQL directly.
- **Connection pooling.** Use a pooler next to the proxy, see [With PgBouncer](#with-pgbouncer).
- **GSS encryption** (`gssencmode`). The proxy answers "no". A client with `gssencmode=prefer`
  goes on with TLS or without encryption. GSSAPI logins inside TLS pass through.
- **Settings the proxy cannot see**, like `set_config('default_transaction_isolation', ...)`
  inside a query, or `ALTER ROLE ... SET`. The isolation level in a report may then be wrong,
  and so may its "unexpected" mark. The race itself is still real.

[Limitations](limitations.md) lists the statements IsoWatch cannot follow. They are the same
for the proxy and the library.

## Is it safe to put in front of my database?

The rule is: **when the proxy is not sure, it sends the message on unchanged and does not
follow it.**

- It removes a column only when the column is its own (named `__isowatch_N`) and stands at the
  end of the row.
- If an answer from PostgreSQL ever does not match what the proxy expects, or a bug in the proxy
  makes it fail, it closes that one connection. It does not send your app wrong data. It logs an
  error and counts it as `Desyncs` in `/stats`.
- The tests run the cases on this page in all five query modes of pgx, and compare every byte
  of every answer with a direct connection. They fail if one connection was closed this way.

??? note "What it does for a check followed by an insert"

    For [a check, then an insert](limitations.md#check-then-insert), the proxy sends the `INSERT`
    through a prepared statement of its own, `__isowatch_check`. It closes and prepares it again
    before every such `INSERT`, so a `DISCARD ALL` or an error cannot leave it out of date. The
    prepared statements of your app are never changed.

### What it costs

On one laptop, with PostgreSQL 18 in Docker, for a transaction that reads one row and updates
it:

| Path | Time |
|---|---|
| straight to PostgreSQL | 450 microseconds |
| through the proxy | about 650 microseconds |
| through a plain TCP forwarder in the same place | about 650 microseconds |

So the cost is the extra network hop, not the work of IsoWatch. Over a real network the hop is
a smaller share. Measure it in your own setup.

The proxy keeps the changed form of each SQL text it saw. Statements that differ only in their
values, like `SET balance = 17 WHERE id = 42` from a driver that writes values into the SQL,
share one from the second time that shape is seen. [Speed](results.md#6-speed) has the numbers.

### How many connections it can hold

Each app connection needs two file descriptors, one to the app and one to PostgreSQL. When
none are left, open connections go on and new ones wait until there is room. The log then says
`cannot accept a connection`. Raise the limit with `ulimit -n`, or `LimitNOFILE` in systemd.

A client that connects and sends nothing is dropped after one minute.

## Where to go next

<div class="iw-next" markdown>
[Watch a Rails or Django app <span>Names, traces and settings, step by step</span>](recipes/rails-django.md)
[Read your first alert <span>What each line says</span>](concepts/anomalies.md)
[Send to a collector <span>For several proxies, metrics and Slack</span>](collector.md)
[Every flag <span>With its environment variable</span>](reference/cli.md#the-proxy)
</div>
