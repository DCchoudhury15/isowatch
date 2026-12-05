# Limitations

IsoWatch follows one rule: **if it is not sure it can rewrite a query safely, it runs the query exactly as written and does not track it.** A wrong rewrite could make a query fail and abort your transaction, which would be worse than missing an anomaly.

Because of that rule, everything below can make IsoWatch **miss** an anomaly. None of it can make IsoWatch report one that did not happen, because every link in the graph comes from versions PostgreSQL itself reported.

`mon.CoverageReport()` shows how many statements on watched tables were tracked, and lists the untracked ones with the reason. See [Adding IsoWatch to an existing app](adopting.md#4-check-what-isowatch-can-see).

## Requirements

* **PostgreSQL 18 or newer.** IsoWatch needs `RETURNING old.xmin`, which arrived in PostgreSQL 18. `capture.New` returns an error on older servers.
* **Go with pgx v5 or `database/sql` (pgx's stdlib driver, lib/pq, and libraries on top such as GORM and sqlx), or any language through the [proxy](proxy.md).** With `database/sql`, sending `BEGIN`, `COMMIT` or `ROLLBACK` as SQL text stops tracking on that connection (see [Adding IsoWatch](adopting.md#or-wrap-a-databasesql-connector-gorm-sqlx-libpq)).
* **Two clusters that are physical copies of each other** (a disk snapshot, `pg_basebackup`, a promoted replica) have the same system identifier and the same xmin on old rows. If both send to one collector, set `Config.Source` (or the proxy's `-source`) to a different name on each. See [Running in production](production.md#3-several-databases).
* **Watched tables must be plain tables with a primary key.** Views and partitioned tables are refused at startup. With `WatchAll` they are skipped instead, and listed in `mon.SkippedTables()`.
* **SQL must go through IsoWatch:** `mon.Wrap(pool)`, `mon.Do`, `mon.Begin`, `mon.WrapConnector`, or the proxy. Statements sent on the plain pool, or straight to the database, are not seen, and not counted in the coverage report.

## Statements that are run unchanged (not tracked)

| Statement | Why |
|---|---|
| `SELECT` with `GROUP BY`, `HAVING`, `DISTINCT` or window functions | Adding a plain column would break the query |
| Aggregates (`count`, `sum`, ...) over a join or subquery, with `FILTER`, or with a volatile function such as `random()` in `WHERE` | See "Aggregates" below |
| `SELECT` with `WITH`, `UNION`, `INTERSECT`, `EXCEPT`, `VALUES`, `SELECT INTO` | Table names may refer to something else; kept simple on purpose |
| Watched tables inside subqueries, or behind a join that has its own alias | Only tables directly in `FROM` (including plain joins) are tracked |
| `MERGE` | Not supported yet |
| Rows read by `INSERT ... SELECT` or by `UPDATE ... FROM` | The write is tracked, the extra read is not |
| Several statements in one string, `SendBatch`, `CopyFrom` | Not supported yet. Through `mon.Wrap`, batches and `CopyFrom` are counted as untracked, so the coverage report shows them. The proxy does track pipelined statements sent one by one (the extended protocol), but not several statements in one string |
| Statements sent through `tx.Raw()` | By design |
| A table alias named `old` or `new` on a write | It would clash with `RETURNING old.x` |
| Queries that use custom result formats (`pgx.QueryResultFormats`) | The formats would not cover the hidden columns |
| Unqualified table names that resolve to a different table on your `search_path` | Only names that resolve to the watched table are matched; otherwise use `schema.table` |

## Anomalies it cannot see yet

* **Phantoms.** "Count the doctors on call" is tracked (see "Aggregates" below), and so is selecting the rows themselves. Both record the rows that matched your `WHERE` at that moment. A row **inserted** by someone else that would have matched (a phantom) is not seen.
* **Anomalies across separate transactions** of one request are only found with `group_by: trace` in the collector, or `checker.ByTrace` in your app. By default each database transaction is checked on its own.
* **Very long transactions.** Transactions are forgotten after the window (2 minutes by default). A cycle with a transaction older than that is missed. Set the window longer than your longest transaction. With `group_by: trace`, a request that runs longer than the window (a worker that keeps one trace open) keeps only its transactions from the last window.
* **Transactions that read very many rows.** A transaction records at most `Config.MaxReads` rows as read (10,000 by default). A race on a row past that limit is missed. `mon.Stats().ReadsCut` counts these transactions; set `MaxReads: -1` for no limit.
* **Transactions linked to very many others.** When a transaction arrives, IsoWatch looks for cycles through it. Cycles of two transactions (most lost updates and write skews) are always found. Longer cycles get a search budget of 16 times `MaxVisit` steps per transaction, so for a transaction linked to thousands of others (for example a long report that commits after others changed what it read) some longer cycles can be missed.
* **The first occurrence.** IsoWatch has to see an anomaly before it can report it or protect against it, so the first one always happens. Run it in staging and load tests too, so most problems are found before production.

## Aggregates

An aggregate over one watched table, like `SELECT count(*) FROM doctors WHERE on_call`, is tracked by adding one hidden column: a subquery with the same `FROM` and `WHERE` that lists the version of every row the aggregate read. It is part of the same statement, so PostgreSQL runs it on the same snapshot.

That is only safe when running the `WHERE` clause twice gives the same rows, so these shapes stay untracked:

* aggregates over a join or a subquery,
* `FILTER (WHERE ...)`, which reads rows it then ignores,
* a volatile function (`random()`, `nextval()`, `clock_timestamp()`, ...) anywhere in the query,
* `GROUP BY`, `HAVING`, `DISTINCT` and window functions.

The hidden column lists the matching rows, but at most one more than `Config.MaxReads` (10,001 by default): the list is picked with `LIMIT`, so PostgreSQL stops early. A `count(*)` over a big table then costs about the same as without IsoWatch, plus up to about 350 KB of hidden column. Rows past the limit are not tracked, and the transaction is counted in `mon.Stats().ReadsCut`.

## Protection

* It only protects **named** transactions (`capture.WithName`), and only the names that took part in an anomaly IsoWatch saw. Other code that could race is not protected.
* It works when checking inside the app (`CheckerSink`), or from the collector through a shared table that the apps read (`protection` in the collector config and `Config.ProtectionStore` in the app, see [Protection from the collector](collector.md#protection-from-the-collector)). The proxy does not protect.
* Only `Do` and `DoSQL` retry. If you use `Begin` (or `db.BeginTx` with `database/sql`) with a protected name, the transaction runs at SERIALIZABLE but you must handle error 40001 yourself.
* Retried transactions run your function again. Do not send emails, charge cards or call other services inside it before the commit.
* On very hot rows, protection means waiting and retries. In the tests (16 workers on one row) it was about 1 to 2 retries per transaction.
* Without a `ProtectionStore`, protection lives in memory: a restart forgets it, and each replica only protects what its own checker saw. With a store, every replica reads the same list and it survives restarts (see [Running in production](production.md#2-share-protection-across-replicas)).

## Things to know

* **"Anomaly" means the history was not serializable.** Some apps accept that on purpose (for example "last write wins" for a profile picture). The alert is still correct, but you may decide it is fine.
* **Apps that lock with their own mechanism** (Redis locks, advisory locks, version checks in code) may look anomalous at the SQL level even when the app is safe. Research shows this is common. Use `IgnoreNames` or `IgnoreTables` for those.
* **Read-only checks of your own writes** are ignored, which is correct: reading your own write is not a dependency.
* **The collector logs** only the first few identical messages per second by default. The example config turns that off. The `isowatch.anomaly` spans are never sampled.
* **Overhead.** Each tracked statement returns a few extra small text columns. In local tests this added about 20 to 55 microseconds per transaction. Measure it in your own setup.
