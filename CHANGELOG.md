# Changelog

All notable changes to IsoWatch are listed here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Before 1.0.0, a minor version (0.x.0) may change the Go API.

The root module (`github.com/DCchoudhury15/isowatch`), the processor module
(`github.com/DCchoudhury15/isowatch/processor/isowatchprocessor`) and the
collector image are released together with the same version. See
[RELEASING.md](RELEASING.md).

## [Unreleased]

## [0.1.1] - 2026-12-24

### Security

- The collector and the proxy are built with Go 1.26.12 and current packages
  (collector 0.167.0). The 0.1.0 collector has 35 known security problems in
  Go and in packages it uses, and the 0.1.0 proxy has 9. Version 0.1.1 has
  none. The library requires newer `golang.org/x/net` and `golang.org/x/text`
  too.
- A new workflow looks for known problems every Monday, in the library, the
  processor, the collector and the proxy. `make vuln` runs the same check.
- [SECURITY.md](SECURITY.md) says how to report a security problem.

### Added

- A [documentation site](https://dcchoudhury15.github.io/isowatch/), built from
  `docs/`: a quickstart, the bugs it finds, how to add it to your app, how to
  fix a bug, how to run it in production, and every setting, flag and metric.
- Metrics `isowatch_last_anomaly_timestamp_seconds` and
  `isowatch_last_lost_write_timestamp_seconds`: when the last one was found.
- `/coverage`: the JSON now has `reads_cut`, the number of transactions that
  read more rows than `MaxReads`, so users of the proxy can see it too.
- All tests also run with PostgreSQL 19.
- [CONTRIBUTING.md](CONTRIBUTING.md).

### Fixed

- The advice for a count. IsoWatch said to add `FOR UPDATE` to
  `SELECT count(*) FROM doctors WHERE on_call`, but PostgreSQL refuses that
  ("FOR UPDATE is not allowed with aggregate functions"). It now gives the
  statement to run before the query, which locks the rows. The same for
  `GROUP BY`, `DISTINCT`, window functions, `UNION` and subqueries.
- When the read and the write ran in two separate transactions, the advice
  now says to put them into one transaction first. A lock alone cannot help
  there.
- The example alert rules in `collector/alerts.yaml` stayed quiet the first
  time a bug happened, because its counter only appears then, already at 1.
  They now fire on the first one. The new rules need collector 0.1.1.

## [0.1.0] - 2026-12-22

The first release.

### Added

#### Library (`github.com/DCchoudhury15/isowatch`)

- `capture`: a wrapper around pgx v5 transactions (`Monitor.Begin`, `Monitor.Do`,
  `WithName`). `Tx` has the same `Exec`, `Query` and `QueryRow` methods as a pgx
  transaction.
- `capture`: `Monitor.Wrap(pool)` returns a `DB` with the pool's `Exec`, `Query`,
  `QueryRow`, `Begin`, `BeginTx`, `SendBatch` and `CopyFrom`, so an existing app
  changes one line. Statements outside a transaction are recorded as
  one-statement transactions. `WithNameContext` names everything a request runs.
- `capture`: `database/sql` support. `Monitor.WrapConnector` and
  `Monitor.WrapDriver` track apps that use `database/sql` (pgx's stdlib
  driver, lib/pq) and libraries on top of it such as GORM and sqlx:
  transactions, one-statement transactions and prepared statements.
  `SQLQuerier` sets up a Monitor through a `*sql.DB`, and `DoSQL` retries
  protected transactions.
- `capture`: `Config.WatchAll` watches every table with a primary key, and
  `ExcludeTables` leaves some out.
- `capture`: the coverage report (`Coverage`, `CoverageReport`, `Handler`,
  `ReportEvery`) shows how many statements on watched tables were tracked, and
  lists the ones that were not, with the reason.
- `capture/rewrite`: adds the row's `xmin` to `SELECT` on watched tables, and
  `RETURNING old.xmin, new.xmin` (PostgreSQL 18) to `UPDATE`, `INSERT` and
  `DELETE`. The extra columns are hidden from your code. Queries it cannot
  rewrite safely run unchanged and are not tracked.
- Simple aggregate reads over one watched table, like
  `SELECT count(*) FROM doctors WHERE on_call`, are tracked, so write skew
  through a count is found.
- `history`: the record of one transaction (rows read, rows written, row
  versions, isolation level, name, trace id).
- `checker`: builds the dependency graph from exact row versions and finds
  cycles. Reports `lost-update`, `write-skew`, `G-single`, `G2-item`, `G1c`
  and `G0`, each with the SQL involved, a plain English summary and a fix.
  Anomalies at an isolation level that should prevent them are marked
  unexpected. Can group by transaction or by trace. Grouped by trace, lost
  writes are counted exactly for a request that reads in one transaction and
  writes in a later one.
- Ignoring accepted races by table or by transaction name (`IgnoreTables`,
  `IgnoreNames`).
- Every transaction carries its cluster (`history.Txn.Source`, the
  `isowatch.txn.source` span attribute): the system identifier by default, or
  `capture.Config.Source` (`-source` in the proxy). Row versions from two
  clusters never match, so several clusters can send to one collector.
- `capture.Config.MaxReads` (10,000 by default) caps the rows one transaction
  records as read; `Stats.ReadsCut` counts the transactions that hit it.
- `checker`: forgetting old transactions and counting lost writes only look
  at what changed, not at every transaction in the window. The readers of a
  hot row are a set, and each new transaction gets one search budget for
  longer cycles (cycles of two are always found). With `ByTrace`, a request
  longer than the window keeps only its recent transactions.
- `capture/rewrite.Cache`: the plan cache keeps the statements an app keeps
  running, instead of emptying itself when full.
- `capture/rewrite.MakeWith` with `Options.MaxAggRows`: the hidden list of an
  aggregate is picked with `LIMIT`, one more than `MaxReads`, so a tracked
  `count(*)` over a big table costs about the same as an untracked one.
- Reads by condition (phantoms). For an aggregate over one table, in a
  `SELECT` or as a subquery in an `UPDATE` or `DELETE` (like Gitea's
  `UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE
  issue_id = $1)`), IsoWatch also records the statement's snapshot
  (`pg_current_snapshot()`) and names the condition by a hash of its SQL and
  parameter values (`history.PredRead`, `history.Read.P`). The checker adds an
  `rw-pred` edge when a read could not see a row that matches its condition
  and that a transaction running at the same time wrote, so a count that
  missed a concurrent insert and was then written over another's count is
  reported (`G-single` with `Anomaly.Phantom`). New kind `G2` for longer
  cycles with such an edge. Only conditions that mean the same rows in every
  session are used (no `now()`, no outer columns, no row level security).
  Works in the pgx wrapper, in `database/sql` (`Recorder.StatementArgs`) and
  in the proxy. `rewrite.Table` has `Columns` and `RowSecurity`.
- Aggregates over two tables joined by an inner join, in a `SELECT` or as a
  subquery in an `UPDATE` or `DELETE` (like Gitea's closed-issue count per
  label). The driving table's own conditions are a read by condition, and
  the rows of the other table it joins to are recorded as reads without
  that table's own conditions, so a change that would alter the count is
  seen. Condition texts are now written in one form (`SELECT 1 FROM
  schema.table WHERE ...`, without the table's own qualifiers), so the same
  condition written with an alias or in a join has the same id.
- `checker`: when a read and a write of one statement run (like `UPDATE
  label SET n = (SELECT count(*) ...)`) form a cycle, the summary says
  "Stale value written to ...", and the fix says to lock the written row at
  the start of the transaction instead of "add FOR UPDATE" to the
  `UPDATE`. A row is only named when every transaction of the cycle writes
  it.
- `SELECT` with `GROUP BY` or `HAVING` (without `LIMIT`) is tracked: one
  hidden column lists the rows the groups were built from, with the
  snapshot when the condition can be used, in the first row of the result
  only. Aggregates over outer joins, `USING`, `NATURAL JOIN` or three or
  more tables record the rows of each watched table as plain reads.
- `INSERT`, `UPDATE` and `DELETE` inside `WITH` are tracked
  (`rewrite.Plan.WriteLists`), and so is the main query of a `WITH`
  statement when it would be tracked on its own. Reads inside a `WITH`
  query are not followed. On Listmonk, tracked statements went from 34% to
  79%.
- `INSERT ... SELECT ... WHERE NOT EXISTS (...)`: the check is a read by
  condition, and the new row is listed as matching it when it does. Two
  such inserts at once that both insert (a double booking) are reported as
  a write skew, also through the proxy.
- `MERGE` is tracked: its writes, with `RETURNING old/new` like `UPDATE`,
  also through the proxy. The rows it reads from its source are not
  followed.
- `capture`: less work per statement in the app. Keys are hashed from the
  bytes PostgreSQL sent without building strings first (the keys are the
  same as before), a read and a write of the same row hash the key once,
  and lists of rows are read by a small parser instead of
  `encoding/json`. Recording a read and an update: 3.3 to 1.5
  microseconds, 32 to 11 allocations. Recording a count over 1,000 rows:
  1.8 to 0.5 ms.
- `checker`: `Options.Compact` drops each transaction's reads and writes
  once the checker has its own copy, and copies the strings it keeps out of
  the history string they came in. The collector and the proxy's `log` sink
  use it: about 930 bytes per transaction in the window instead of 1.4 KB.
- `history`: a faster encoder and decoder for the history attribute. The
  JSON is the same bytes as before; anything unusual falls back to
  `encoding/json`.
- `checker`: the window is kept in blocks of records that refer to each
  other by number, with no pointers in most of it, so Go's garbage
  collector does not have to scan it. Rows and row versions are numbers.
  About twice as fast per transaction, a quarter of the timer work, and
  about 20% less memory per transaction in the collector. Results are the
  same as before.
- Sinks: `NewCheckerSink` checks inside the app, `NewOTelSink` sends
  `isowatch.txn` spans through the app's tracer provider, `MultiSink` does
  both. `NewOTLPSink` and `NewExporterSink` send every transaction to the
  collector whatever the app samples, and drop spans instead of slowing the
  app when the collector is slow. `ExporterSink.Stats` counts sent, dropped
  and failed spans, `ExporterOptions.Logger` hears when dropping or failing
  starts and stops, and `MaxBatchBytes` keeps one large transaction from
  making the collector refuse a whole batch.
- Protection: `Monitor.ProtectFrom(anomaly)` and `Monitor.Protect(name)` run the
  named transactions at SERIALIZABLE from then on, and `Do` retries them on
  error 40001.
- `protection`: a shared list of protected names in a PostgreSQL table
  (`protection.NewPostgres`). With `Config.ProtectionStore`, a name protected
  on one replica reaches every replica within `ProtectionPoll` (5s by
  default). A store that is down never breaks the app.
- Protection that ends: with `Config.ProtectFor`, a name that `ProtectFrom`
  protects runs at SERIALIZABLE for that long after the last anomaly it was
  in. The end is kept in the table's `expires_at` column, so every replica
  stops at the same time. A table made earlier gets the column on first use
  when the app owns it, and works as before when it does not.
- Check, then insert: a `SELECT` (or `count(*)`) that finds nothing, followed
  by an `INSERT` into the same table. The `INSERT` also returns, for each
  condition the transaction read on that table, whether its new row matches,
  and its snapshot, so two transactions that both book the same room are
  reported as a write skew. The alert suggests a unique index or an exclusion
  constraint. Works with pgx, `database/sql` and the proxy. `CanCheck`,
  `Monitor.CheckConds`, `Monitor.CheckPlan`, `CheckFrom` and
  `Recorder.Checks` let a program that sends statements itself use it.
- `SELECT EXISTS (SELECT ... FROM t WHERE ...)` is tracked as a read by
  condition, with at most one of the rows it found and its snapshot, like an
  aggregate.
- Statements with values written into the SQL (the simple query protocol,
  drivers that interpolate values, SQL built with `Sprintf`) share one plan
  of their shape, from the second time the shape is seen and only after it is
  checked against a full plan. Planning one takes about 1 microsecond instead
  of 48.
- `search_path`: on a connection with another `search_path` than the one the
  watched tables were found with (one schema per tenant, for example), a
  name without a schema can mean another table. Only tables named with their
  schema are tracked there, and the coverage report lists the other
  statements. `public` and `"$user", public` are the same path unless the
  Monitor's role has a schema of its own. `Monitor.SamePath` and
  `Monitor.PlanQualified` do this for a program that sends statements
  itself. With `database/sql` drivers other than pgx's, IsoWatch asks with
  `SHOW search_path`, once per connection and again after a statement that
  can change it.
- `isowatchtest`: fails `go test` with a readable report when IsoWatch sees an
  anomaly, unless the test expects it (`ExpectAnomaly`). `Concurrently` runs a
  function many times at once so races really happen.

#### Collector processor (`processor/isowatchprocessor`)

- Big batches are decoded on other cores in chunks of 64 spans while the
  checker takes the chunks already decoded, in order, so results are the
  same. About 14% faster per transaction on 12 cores. Anomaly spans carry
  `isowatch.anomaly.phantom` and webhook messages `anomaly.phantom` when a
  read by condition missed a row.
- An OpenTelemetry Collector processor that checks `isowatch.txn` spans and
  adds an `isowatch.anomaly` span, linked to the other requests, to the trace
  of the request that completed each anomaly. Settings: `window`, `group_by`,
  `max_depth`, `evict_interval`, `drop_txn_spans`, `ignore_tables`,
  `ignore_names`.
- Issues: one bug that happens many times is one issue, with one anomaly span
  and then a running count (`report`, `issue_interval`, `max_issues`).
- Metrics on the collector's own endpoint: `isowatch_anomalies`,
  `isowatch_lost_writes`, `isowatch_transactions`, `isowatch_decode_errors`,
  `isowatch_notifications_dropped`, `isowatch_issues` and
  `isowatch_window_transactions`.
- `webhook`: posts each new issue as JSON. Slack and similar chat webhooks
  work as is. The URL is never logged.
- `protection`: writes the names in each anomaly to the same table the apps
  read, so the collector protects transactions for every replica.
  `protection.duration` ends a name's protection that long after the last
  anomaly it was in.
- `isowatch_lost_writes` is counted per table (the `table` label), also
  when one measurement has writes on several tables. An issue gets the lost
  writes of a table only when it is the only active issue on it, so two bugs
  on one table never get each other's counts.
- Prometheus alert rules in `collector/alerts.yaml`, with tests
  (`make test-alerts`).

#### Proxy (`cmd/isowatch-proxy`)

- A PostgreSQL wire protocol proxy, so apps in any language can use IsoWatch
  by changing only their connection string. It follows the simple and the
  extended protocol (prepared statements, portals, row limits, binary
  results, pipelining), transactions with and without `BEGIN`, savepoints,
  isolation levels and `search_path`, and passes authentication and cancel
  requests through. Replies reach the app byte for byte as PostgreSQL sent
  them. sqlcommenter comments (`traceparent`, `route`, `controller`,
  `action`, `isowatch_name`) link transactions to traces and name them.
  Anomalies go to its log, or every transaction to the collector
  (`-sink otlp`). `/stats` and `/coverage` show what it saw; with
  `-sink otlp`, `/stats` also shows sent, dropped and failed spans.
  It does not start when its `-http` address is taken.
- Proxy TLS. Apps can connect with TLS (`-tls-cert`, `-tls-key`, also
  PostgreSQL 17's direct TLS with the ALPN protocol `postgresql`), and
  `-tls-require` refuses apps without it (error 28000). The certificate is
  read again when its files change. To PostgreSQL, `-upstream-sslmode`
  (`disable`, `prefer`, `require`, `verify-ca`, `verify-full`) works like
  libpq's, with `-upstream-sslrootcert` and a client certificate
  (`-upstream-sslcert`, `-upstream-sslkey`); cancel requests go the same
  way. Bytes sent after an SSLRequest and before the handshake close the
  connection (as PostgreSQL does since CVE-2021-23214). With TLS on both
  sides, SCRAM channel binding only works when the proxy uses PostgreSQL's
  own certificate: the proxy warns once at start when it does not, and adds
  a hint to the login error (see docs/proxy.md). Library: `Config.ClientTLS`,
  `RequireTLS`, `UpstreamTLS`, `UpstreamTLSFallback` and `LoadKeyPair`.
- The proxy works with PgBouncer on either side of it, in session and in
  transaction pooling (see [the docs](docs/proxy.md#with-pgbouncer)).
- One bad connection does not hurt the others: when the proxy has no file
  descriptors left it waits for some to close, a client that sends nothing is
  dropped after a minute, and an internal error ends only the connection that
  ran into it.
- sqlcommenter comments are cut out with IsoWatch's own SQL reader, in 0.4
  microseconds per statement. A fuzz test checks it against PostgreSQL's
  scanner.
- `capture.Recorder` (with `Monitor.Plan` and `Monitor.CountUntracked`)
  records transactions for programs that run the SQL themselves, like the
  proxy.

#### Running it

- The collector image `ghcr.io/dcchoudhury15/isowatch-collector` for
  linux/amd64 and linux/arm64. It runs as a non-root user, serves a health
  check on port 13133 and the metrics on port 8888.
- The proxy image `ghcr.io/dcchoudhury15/isowatch-proxy` for linux/amd64
  and linux/arm64: a static binary on a distroless base, non-root.
- `examples/trials`: scripts that run Gitea and Listmonk through the proxy
  and print what it found.
- Collector binaries for linux and darwin (amd64, arm64) on each GitHub
  release.
- `examples/bank`: a demo service with a lost update and a write skew bug,
  fixed versions of both, a load generator that prints why requests failed,
  and `go test` examples.
- Docker Compose demo with PostgreSQL 18, Jaeger and the collector.
- CI with real PostgreSQL 18 tests, and a release workflow.
- Docs: [installing](docs/install.md), [the proxy](docs/proxy.md), [adding IsoWatch to an existing app](docs/adopting.md),
  [testing](docs/testing.md), [production](docs/production.md),
  [the collector](docs/collector.md), [metrics and alerts](docs/alerts.md).

### Fixed

For people who used `main` before this release:

- Proxy: when an app was killed or its network went away, its PostgreSQL
  session stayed open, with its transaction and its locks. The proxy now
  passes the end of the connection on, so PostgreSQL rolls back at once.
- Library: when a function given to `Do` or `DoSQL` panicked and the app
  recovered (as web servers do), the connection never went back to the pool
  and its transaction stayed open. Now it is rolled back first.
- Proxy: running out of file descriptors stopped the proxy, and with it every
  open connection.
- `search_path`: a statement that named a watched table without its schema
  could fail with "column does not exist" after `SET LOCAL search_path` in
  the library, or after `set_config` or a `DO` block in the same batch
  through the proxy. A prepared statement used once on another path was not
  tracked again, or was lost when it could not be prepared there.
- Proxy: `Config.SearchPath` is gone. The Monitor knows its own path.

[Unreleased]: https://github.com/DCchoudhury15/isowatch/compare/v0.1.1...HEAD
[0.1.1]: https://github.com/DCchoudhury15/isowatch/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/DCchoudhury15/isowatch/releases/tag/v0.1.0
