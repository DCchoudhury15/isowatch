# The IsoWatch proxy: any language, no code change

The Go library needs your app to use pgx. Most apps with these bugs are written in Ruby, Python, Java or Node. For them, IsoWatch has a proxy: a small server that speaks the PostgreSQL protocol. Your app connects to the proxy instead of to PostgreSQL. The only change is the connection string.

```text
app (any language)  --->  isowatch-proxy  --->  PostgreSQL 18
                               |
                               +--> anomalies in its log, or isowatch.txn spans to the IsoWatch collector
```

The proxy does what the Go library does: it rewrites statements on watched tables to also return the row versions (`xmin`), removes those extra columns before your app sees the results, and checks or sends each committed transaction. Your app gets exactly the same bytes it would get from PostgreSQL. The tests check that, message by message.

## Run it

Build it (needs Go 1.26 and a C compiler, because it uses the PostgreSQL SQL parser):

```bash
make proxy                     # build/isowatch-proxy
# or
go install github.com/DCchoudhury15/isowatch/cmd/isowatch-proxy@latest
# or the image (linux/amd64 and linux/arm64, from the first release on)
docker pull ghcr.io/dcchoudhury15/isowatch-proxy:latest
```

The image takes the same flags, and every flag can be set with its `ISOWATCH_*` variable instead. Pass the password as `PGPASSWORD` (`docker run -e PGPASSWORD ...`), so it stays out of the command line. It listens on 6432, runs as a non-root user and has no shell. Build it yourself with `docker build -f docker/proxy.Dockerfile -t isowatch-proxy .`.

Start it next to your database:

```bash
export PGPASSWORD=...          # the password of the -dsn user, read by the driver
isowatch-proxy \
  -listen :6432 \
  -upstream db.internal:5432 \
  -dsn 'postgres://isowatch@db.internal:5432/app' \
  -tables accounts,orders \
  -http :9187
```

Then point your app at the proxy, for example `postgres://app@proxy-host:6432/app` with the same password as before. Users, passwords and SCRAM authentication pass through unchanged: the proxy never sees or needs your app's password.

| Flag | Environment variable | What it does |
|---|---|---|
| `-listen` | `ISOWATCH_LISTEN` | Where apps connect. Default `:6432`. |
| `-upstream` | `ISOWATCH_UPSTREAM` | Your PostgreSQL server, `host:port`. Required. |
| `-dsn` | `ISOWATCH_DSN` | A connection string the proxy uses once at start, to read the watched tables, the default isolation level and the `search_path`. Tables created later are not watched until the proxy restarts, so let the app's migrations run first. If the app's tables are in a schema named like its database user, use that user here too. Required. |
| `-tables` | `ISOWATCH_TABLES` | Tables to watch, comma separated: `accounts,billing.ledger`. |
| `-watch-all` | `ISOWATCH_WATCH_ALL` | Watch every table with a primary key instead. |
| `-exclude` | `ISOWATCH_EXCLUDE` | Never watch these: `schema.table`, `table` or `schema.*`. |
| `-sink` | `ISOWATCH_SINK` | `log` (default): check inside the proxy and log each anomaly. `otlp`: send every transaction to an [IsoWatch collector](collector.md). |
| `-otlp-endpoint` | `ISOWATCH_OTLP_ENDPOINT` | The collector's OTLP/HTTP `host:port`, for `-sink otlp`. |
| `-otlp-insecure` | `ISOWATCH_OTLP_INSECURE` | Plain HTTP to the collector. |
| `-group-by` | `ISOWATCH_GROUP_BY` | For `-sink log`: `transaction` (default) or `trace`. |
| `-keys` | `ISOWATCH_KEYS` | `hash` (default) stores a hash of primary keys, `raw` the values. |
| `-source` | `ISOWATCH_SOURCE` | Name of this PostgreSQL cluster. Default: its system identifier. Set it when two clusters are physical copies of each other and send to one collector. |
| `-http` | `ISOWATCH_HTTP` | Serves `/stats` and `/coverage` (see below). Off when empty. The proxy does not start when this address is taken. |
| `-tls-cert`, `-tls-key` | `ISOWATCH_TLS_CERT`, `ISOWATCH_TLS_KEY` | Certificate and key (PEM files) for apps that connect with TLS. See [TLS](#tls). |
| `-tls-require` | `ISOWATCH_TLS_REQUIRE` | Refuse apps that connect without TLS. |
| `-upstream-sslmode` | `ISOWATCH_UPSTREAM_SSLMODE` | TLS to PostgreSQL, with libpq's names: `disable` (default), `prefer`, `require`, `verify-ca`, `verify-full`. |
| `-upstream-sslrootcert` | `ISOWATCH_UPSTREAM_SSLROOTCERT` | CA file for `verify-ca` and `verify-full`. Default: the system's CAs. |
| `-upstream-sslcert`, `-upstream-sslkey` | `ISOWATCH_UPSTREAM_SSLCERT`, `ISOWATCH_UPSTREAM_SSLKEY` | A client certificate for PostgreSQL, if it asks for one. |

With `-sink log`, one proxy checks the transactions of every app that connects to it. If you run several proxies, or also use the Go library somewhere, use `-sink otlp` and one collector, so one checker sees everything.

Stop it with SIGTERM: it stops accepting connections and waits up to 10 seconds for open ones to end.

## Link anomalies to your traces and name your transactions

The proxy reads [sqlcommenter](https://google.github.io/sqlcommenter/) comments from your SQL:

```sql
SELECT balance FROM accounts WHERE id = $1 /*traceparent='00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01',route='%2Fdeposit'*/
```

* `traceparent` puts the transaction into your request's trace, so anomaly spans link to your requests, and `group_by: trace` works.
* The transaction's **name** comes from `isowatch_name`, else `route`, else `controller` and `action` (as `controller#action`), else `controller` or `action` alone. Names are what you see in alerts, what `ignore_names` matches, and what protection works on. Use one name per kind of transaction, not per request.
* Both the sqlcommenter form `key='value'` and the `key:value` form of Rails' query log tags are read.
* Comments are removed before a statement is planned and put back after it is rewritten, so they still reach your database logs. They are never stored in the transaction history.

How to turn the comments on:

| Stack | How |
|---|---|
| Rails 7+ | `config.active_record.query_log_tags_enabled = true`, with tags like `:controller, :action`. For trace ids, add a tag for the current `traceparent`. |
| Django | The [sqlcommenter middleware for Django](https://google.github.io/sqlcommenter/python/django/), or the OpenTelemetry instrumentation for Django or psycopg with its SQL commenter option turned on. |
| Spring / Hibernate | The [sqlcommenter for Java](https://google.github.io/sqlcommenter/java/). |
| Node | [`@opentelemetry/instrumentation-pg`](https://www.npmjs.com/package/@opentelemetry/instrumentation-pg) with `addSqlCommenterCommentToQueries: true`, or the sqlcommenter packages for Knex and Sequelize. |
| Go | Use the Go library instead of the proxy: it supports pgx and `database/sql` (GORM, sqlx). |

Without comments, everything still works. Transactions just have no name and no trace.

## TLS

The proxy can use TLS on both sides.

**Between the app and the proxy.** Give the proxy a certificate and key with `-tls-cert` and `-tls-key`. Apps then connect as they would to PostgreSQL with TLS: `sslmode=require`, `verify-ca` or `verify-full` (the certificate must name the host the app connects to), and also PostgreSQL 17's `sslnegotiation=direct`. The proxy reads the files again when they change, so a renewed certificate (for example from cert-manager) is used for new connections without a restart. With `-tls-require`, an app that connects without TLS gets the error 28000, as from a PostgreSQL that only allows `hostssl`. Without `-tls-cert`, the proxy answers "no" to the TLS request, as before: an app with `sslmode=prefer` (the default of libpq and pgx) continues without TLS, and one with `sslmode=require` fails.

**Between the proxy and PostgreSQL.** `-upstream-sslmode` works like libpq's `sslmode`. `require` encrypts and checks nothing (with `-upstream-sslrootcert` it checks the CA, as in libpq). `verify-ca` checks that a CA you trust signed the certificate. `verify-full` also checks that the certificate names the host in `-upstream`. `prefer` falls back to no TLS when the server does not offer it. Cancel requests go the same way. The `-dsn` connection is separate: set `sslmode` in it too.

**SCRAM channel binding.** With TLS on both sides, logins with SCRAM fail by default, with `SCRAM channel binding check failed`. libpq and pgx tie a SCRAM login to the certificate they see when the connection uses TLS (`channel_binding=prefer`). They see the proxy's certificate, PostgreSQL checks its own, and the two do not match. That check exists to catch a server in the middle, which is what a proxy that ends TLS is. The proxy cannot change the login to make it pass, because the binding is signed with the password. There are two ways out:

* Give the proxy PostgreSQL's own certificate and key (`-tls-cert` and `-tls-key` set to the files of `ssl_cert_file` and `ssl_key_file`). The certificate must then also name the proxy's host for `verify-full`. Channel binding works, even with `channel_binding=require`.
* Or connect with `channel_binding=disable`. The login is still SCRAM, and the connection is still encrypted.

The proxy logs a warning at its first TLS connection to PostgreSQL when its certificate is not PostgreSQL's, and adds a hint with these two ways to the error the app gets. With TLS on one side only, or with password methods other than SCRAM, there is nothing to do.

Tested with PostgreSQL 18.6 set to accept only TLS logins, the proxy in `verify-full` to it and requiring TLS from apps, and 20 `psql` clients racing on one row: 182 updates lost in the database, 182 counted by the proxy, no errors.

## What it follows

* **Both protocols.** The simple query protocol (psql, many drivers for plain statements) and the extended protocol (prepared statements, with named and unnamed statements and portals, `Describe`, row limits, binary and text result formats, and pipelining).
* **Transactions.** Statements inside `BEGIN` ... `COMMIT`, statements on their own (each is its own transaction), and pipelines without `BEGIN` (one implicit transaction up to `Sync`). A transaction is reported only when PostgreSQL confirmed the commit: a `ROLLBACK`, a failed `COMMIT`, an error in a statement without `BEGIN`, and `PREPARE TRANSACTION` are not reported. `ROLLBACK TO SAVEPOINT` forgets the writes made after the savepoint.
* **Isolation level.** From `BEGIN ISOLATION LEVEL ...`, `SET TRANSACTION`, `SET default_transaction_isolation`, `SET SESSION CHARACTERISTICS`, the connection's startup parameters (`options=-c default_transaction_isolation=...`), and otherwise the database default read with `-dsn`.
* **search_path.** PostgreSQL 18 tells the client its `search_path` whenever it changes, and the proxy listens. On a connection whose `search_path` is not the one the proxy read the tables with, a table name without a schema may mean another table (for example one schema per tenant). There, only statements that name the schema (`public.accounts`) are tracked, and `/coverage` lists the others. `public` and the default `"$user", public` are the same path, unless the `-dsn` user has a schema of its own. Prepared statements made earlier are prepared again for the new path, without the app noticing. When the path is back, they are tracked again.
* **The end of a connection.** When an app closes its connection, is killed, or its network goes away, PostgreSQL ends the session as it does without the proxy: an open transaction is rolled back and its locks are released.
* **Cancel requests** are passed on to PostgreSQL.
* **Prepared statements** closed with `Close`, `DEALLOCATE` or `DISCARD ALL`.

## With PgBouncer

The proxy opens one PostgreSQL connection for each app connection. If you use PgBouncer to keep that number small, keep it. The proxy works on both sides of it, in session and in transaction pooling:

* **app, PgBouncer, proxy, PostgreSQL.** Point PgBouncer's `host` and `port` at the proxy. No app changes at all.
* **app, proxy, PgBouncer, PostgreSQL.** Point the app at the proxy, and `-upstream` at PgBouncer.

Point `-dsn` at PostgreSQL itself in both cases. Things to know:

* In transaction pooling, a driver that uses prepared statements needs `max_prepared_statements` above 0 in PgBouncer (1.21 or newer). That is the same without IsoWatch, and the proxy needs nothing more.
* PgBouncer refuses connections that set something it does not know at the start, like `options=-c default_transaction_isolation=serializable`. If you tell it to ignore that (`ignore_startup_parameters`) and it stands between the proxy and PostgreSQL, the proxy still sees the setting but PostgreSQL does not. The isolation level in a report is then wrong.

The tests that count anomalies and compare results run with PgBouncer in transaction pooling on both sides too.

## What is not supported yet

* **GSS encryption** (`gssencmode`). The proxy answers "no", so a client with `gssencmode=prefer` continues with TLS or without encryption. GSSAPI logins inside TLS pass through.
* **Connection pooling.** Each app connection gets its own PostgreSQL connection. Use a pooler next to the proxy, see [With PgBouncer](#with-pgbouncer).
* **Several statements in one string** (like `UPDATE a ...; UPDATE b ...`) are forwarded untracked, and the transaction they run in is not reported, because the proxy cannot follow it statement by statement. Some drivers send batches this way, for example pgx in simple protocol mode.
* **Protection.** The proxy does not switch transactions to SERIALIZABLE or retry them. The Go library and the collector do. Use the anomaly reports to fix the code.
* **Settings changed in ways the proxy cannot see**, like `set_config('default_transaction_isolation', ...)` inside a query, or a default set per role or database with `ALTER ROLE ... SET`. The isolation level shown in a report may then be wrong. Anomalies are still real; only the "unexpected" flag can be wrong.
* **Replication connections and COPY data.** `COPY` works, but is not tracked.
* Everything in [Limitations](limitations.md) about which statements are tracked applies to the proxy too.

## Is it safe to put in front of my database?

The proxy follows the IsoWatch rule: when it is not sure, it forwards the message unchanged and does not track it. It removes a column only when the column is one of its own (named `__isowatch_N`) at the end of a row description. If a reply from PostgreSQL ever does not match what the proxy expects, or a bug makes it fail, it closes that one connection rather than send your app wrong data, logs an error, and counts it in `/stats` as `Desyncs` (it should stay 0). The tests run every scenario above in all five pgx query modes, compare every byte of every reply with a direct connection, and fail if any connection was closed this way.

For a check followed by an insert (see [Limitations](limitations.md#check-then-insert)), the proxy sends the `INSERT` through a prepared statement of its own, `__isowatch_check`. It closes and prepares it again before every such `INSERT`, so a `DISCARD ALL` or an error cannot leave it stale, and your app's prepared statements are never changed.

Each app connection needs two file descriptors in the proxy, one to the app and one to PostgreSQL. When none are left, the open connections go on, and new ones wait until there is room (the log says `cannot accept a connection`). Raise the limit with `ulimit -n`, or `LimitNOFILE` in systemd. A client that connects and sends nothing is dropped after one minute.

It adds one network hop and some parsing. Rewritten statements are cached by their SQL text. Statements that differ only in their values, like `UPDATE accounts SET balance = 17 WHERE id = 42` sent by a driver that writes values into the SQL, share one plan from the second time their shape is seen (see [results, section 6](results.md#6-speed)).

On one laptop, against PostgreSQL 18 in Docker, a transaction that reads one row and updates it took 450 microseconds direct and about 650 through the proxy. A bare TCP forwarder in the same place also took about 650, so that cost is the extra hop, not IsoWatch. Measure it in your own setup: over a real network the hop is a smaller share.

## Check that it works

`/stats` shows the counters (shortened):

```json
{"capture":{"Committed":200,"Tracked":400,"Untracked":200,"Reasons":{"no watched table":200}},
 "lost_writes":136,
 "proxy":{"Connections":200,"Active":0,"Desyncs":0}}
```

This is real output from 20 `psql` sessions running a read-then-write deposit 10 times each through the proxy. The database lost 136 of the 200 deposits, and IsoWatch counted 136 lost writes. (`lost_writes` is only there with `-sink log`.)

`/coverage` shows how many statements on watched tables were tracked, and lists the ones that were not, with the reason (`?format=text` for a readable report). See [Adding IsoWatch to an existing app](adopting.md#4-check-what-isowatch-can-see).
