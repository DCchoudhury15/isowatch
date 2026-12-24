# Any other language

If your app is not in Go, use the proxy. It is a small program between your app and PostgreSQL. You
change the host and the port in your app. Nothing else changes.

```mermaid
flowchart LR
    A["Your app"] --> P["isowatch-proxy<br/>port 6432"] --> D[("PostgreSQL 18<br/>port 5432")]
```

The proxy adds a few columns to your SQL and removes them from the answer. Your app gets exactly the
same answer as before.

For Go apps, use the [library](adopting.md). It can also [protect](concepts/protection.md) your code, and the
proxy cannot.

## 1. Start the proxy

=== "Docker"

    ```bash
    export PGPASSWORD=...
    docker run --rm -p 6432:6432 -p 9187:9187 -e PGPASSWORD \
      ghcr.io/dcchoudhury15/isowatch-proxy:latest \
      -upstream db.internal:5432 \
      -dsn 'postgres://isowatch@db.internal:5432/app' \
      -tables accounts,orders \
      -http :9187
    ```

=== "Without Docker"

    ```bash
    go install github.com/DCchoudhury15/isowatch/cmd/isowatch-proxy@latest

    export PGPASSWORD=...
    isowatch-proxy \
      -upstream db.internal:5432 \
      -dsn 'postgres://isowatch@db.internal:5432/app' \
      -tables accounts,orders \
      -http :9187
    ```

    To build it you need Go 1.26 and a C compiler.

When it is ready, it logs `isowatch-proxy started`.

| Flag | What it is |
|---|---|
| `-upstream` | the address of PostgreSQL. **Required** |
| `-dsn` | a connection that the proxy uses once, at the start, to look up your tables. **Required** |
| `-tables` | the tables to watch |
| `-watch-all` | watch all tables with a primary key. Use `-exclude` to leave some out |
| `-listen` | the port for your apps. Default: `:6432` |
| `-http` | an address that shows numbers about the proxy. Off by default |

[Commands](reference/cli.md#the-proxy) lists all flags.

About `-dsn`:

- Give the password in `PGPASSWORD`, not in the command.
- This user needs no rights on your tables.
- Create your tables before you start the proxy. Tables that you add later are not watched until you restart it.

## 2. Connect your app

Change only the host and the port:

```text
before:  postgres://app@db.internal:5432/app
after:   postgres://app@proxy-host:6432/app
```

User, password and database stay the same. The proxy never sees your app's password.

## 3. Add names to your SQL { #names-and-traces }

Without a name, an alert shows the SQL but not which part of your app ran it. The proxy reads the name from
a comment in the SQL:

```sql
SELECT balance FROM accounts WHERE id = $1 /*route='%2Fdeposit'*/
```

Most frameworks can add these comments for you:

| Framework | How |
|---|---|
| Rails 7 and newer | `config.active_record.query_log_tags_enabled = true`. [Example](recipes/rails-django.md) |
| Django | a small middleware, or OpenTelemetry. [Example](recipes/rails-django.md) |
| Spring, Hibernate | [sqlcommenter for Java](https://google.github.io/sqlcommenter/java/) |
| Node | [`@opentelemetry/instrumentation-pg`](https://www.npmjs.com/package/@opentelemetry/instrumentation-pg) with `addSqlCommenterCommentToQueries: true` |

The proxy uses the first of these it finds: `isowatch_name`, `route`, `controller` with `action`,
`controller`, `action`.

It also reads `traceparent`. This is the id of the request in your tracing tool. With it, an alert links to the
request.

??? note "If your code reads and saves without a transaction"

    Then the proxy must check whole requests. Start it with `-group-by trace`, and make sure that your SQL
    carries `traceparent`. Without this, the proxy checks each statement alone and finds nothing.

## 4. Check that it works

```bash
curl -s localhost:9187/stats
```

```json
{"capture":{"Committed":200,"Tracked":400,"Untracked":200,"Reasons":{"no watched table":200}},
 "lost_writes":183,
 "proxy":{"Connections":20,"Active":0,"Desyncs":0}}
```

| Number | What it should do |
|---|---|
| `Tracked` | go up when your app uses a watched table. If it stays 0, your app does not use the proxy, or `-tables` is wrong |
| `lost_writes` | this is how many writes were lost |
| `Desyncs` | stay at 0 |

This example is real. 200 deposits ran at once, the database lost 183, and the proxy counted 183.

Alerts are in the log of the proxy. `/coverage?format=text` shows which SQL it
[could not follow](adopting.md#4-check-what-isowatch-can-see).

## Several proxies

If you run more than one proxy, send their records to one [collector](collector.md):

```bash
isowatch-proxy ... -sink otlp -otlp-endpoint otel-collector:4318 -otlp-insecure
```

`-otlp-insecure` means HTTP without encryption.

## Encryption (TLS) { #tls }

There are two connections, and you set each one on its own.

**From your app to the proxy:**

```bash
isowatch-proxy ... -tls-cert server.crt -tls-key server.key -tls-require
```

`-tls-require` refuses apps that connect without encryption. If you renew the certificate files, you do not need to
restart.

**From the proxy to PostgreSQL:**

```bash
isowatch-proxy ... -upstream-sslmode verify-full -upstream-sslrootcert ca.crt
```

`-upstream-sslmode` takes the same values as `sslmode` in PostgreSQL. The default is `disable`. The `-dsn` connection
is separate, so set `sslmode` there too.

??? note "Logins fail with \"SCRAM channel binding check failed\""

    This happens when both connections use TLS. Your app checks the certificate of the proxy, and PostgreSQL checks
    its own. They are different, so the login fails. There are two ways to fix it:

    - Give the proxy the same certificate and key that PostgreSQL uses.
    - Or add `channel_binding=disable` to the connection string of your app. The password is still protected, and the
      connection is still encrypted.

## With PgBouncer { #with-pgbouncer }

The proxy works before or after PgBouncer:

| Order | What to change |
|---|---|
| app, PgBouncer, **proxy**, PostgreSQL | `host` and `port` in PgBouncer point to the proxy |
| app, **proxy**, PgBouncer, PostgreSQL | your app points to the proxy, and `-upstream` to PgBouncer |

In both cases, `-dsn` points to PostgreSQL itself.

??? note "PgBouncer settings to check"

    - With transaction pooling and prepared statements, `max_prepared_statements` must be above 0. PgBouncer needs this
      with or without IsoWatch.
    - If `ignore_startup_parameters` hides a setting from PostgreSQL, the isolation level in an alert can be wrong.

## Is it safe?

If the proxy is not sure about a statement, it sends it on unchanged and does not check it.

If an answer from PostgreSQL looks wrong to the proxy, it closes that one connection. It does not send wrong data
to your app. It counts this as `Desyncs`. The tests compare every byte of every answer with a direct connection.

**What it costs.** On one laptop, one transaction took 450 microseconds without the proxy and about 650 with it. A
proxy that does nothing also took about 650. So the time is for the extra network step, not for the checks.

**Connections.** Each app connection needs two open files. If the log says `cannot accept a connection`, raise the
limit with `ulimit -n`.

**Stopping it.** Send SIGTERM. The proxy waits up to 10 seconds for open connections.

## What it does not do

- It does not [protect](concepts/protection.md) code. Use the alerts to [fix the bug](recipes/fix-a-race.md).
- It does not check several statements in one string (`UPDATE ...; UPDATE ...`) or `COPY`. They still work.
- It does not pool connections. Use PgBouncer for that.
- It does not support replication connections. Connect those directly to PostgreSQL.

[What it cannot see](limitations.md) is the same for the proxy and the library.
