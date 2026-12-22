# Limitations

IsoWatch follows one rule: **if it is not sure it can rewrite a query safely, it runs the query exactly as written and does not track it.** A wrong rewrite could make a query fail and abort your transaction, which would be worse than missing an anomaly.

Because of that rule, everything below can make IsoWatch **miss** an anomaly. None of it can make IsoWatch report one that did not happen, because every link in the graph comes from versions PostgreSQL itself reported.

`mon.CoverageReport()` shows how many statements on watched tables were tracked, and lists the untracked ones with the reason. See [Adding IsoWatch to an existing app](adopting.md#4-check-what-isowatch-can-see).

## Requirements

* **PostgreSQL 18 or newer.** IsoWatch needs `RETURNING old.xmin`, which arrived in PostgreSQL 18. `capture.New` returns an error on older servers.
* **Go with pgx v5 or `database/sql` (pgx's stdlib driver, lib/pq, and libraries on top such as GORM and sqlx), or any language through the [proxy](proxy.md).** With `database/sql`, sending `BEGIN`, `COMMIT` or `ROLLBACK` as SQL text stops tracking on that connection (see [Adding IsoWatch](adopting.md#or-wrap-a-databasesql-connector-gorm-sqlx-libpq)).
* **Two clusters that are physical copies of each other** (a disk snapshot, `pg_basebackup`, a promoted replica) have the same system identifier and the same xmin on old rows. If both send to one collector, set `Config.Source` (or the proxy's `-source`) to a different name on each. See [Running in production](production.md#3-several-databases).
* **Tables are found once, at start.** `capture.New` (and the proxy) read the watched tables when they start. A table created later, for example by a migration that runs after the app starts, is not watched until the next start, and its statements are counted as "no watched table". Run migrations before IsoWatch starts.
* **Watched tables must be plain tables with a primary key.** Views and partitioned tables are refused at startup. With `WatchAll` they are skipped instead, and listed in `mon.SkippedTables()`.
* **SQL must go through IsoWatch:** `mon.Wrap(pool)`, `mon.Do`, `mon.Begin`, `mon.WrapConnector`, or the proxy. Statements sent on the plain pool, or straight to the database, are not seen, and not counted in the coverage report.

## Statements that are run unchanged (not tracked)

| Statement | Why |
|---|---|
| `SELECT` with `DISTINCT` or window functions | Adding a plain column would break the query |
| `GROUP BY` or `HAVING` together with `LIMIT`, `OFFSET`, `DISTINCT`, `FILTER`, a window function or a volatile function | See "GROUP BY and HAVING" below |
| Aggregates (`count`, `sum`, ...) over only a subquery or a join with its own alias, with `FILTER`, or with a volatile function such as `random()` | See "Aggregates" below |
| Reads inside a `WITH` query, and `WITH RECURSIVE` | See "WITH queries" below |
| `SELECT` with `UNION`, `INTERSECT`, `EXCEPT`, `VALUES`, `SELECT INTO` | Kept simple on purpose |
| Watched tables inside subqueries, or behind a join that has its own alias | Only tables directly in `FROM` (including plain joins) are tracked. Two exceptions: an aggregate subquery in an `UPDATE`'s `SET` or `WHERE`, or a `DELETE`'s `WHERE`, and a `NOT EXISTS` that guards an `INSERT ... SELECT`, are tracked as reads by condition when they meet the rules below |
| Rows read by `INSERT ... SELECT`, by `UPDATE ... FROM`, or from the source of a `MERGE` | The write is tracked, the extra read is not |
| Several statements in one string, `SendBatch`, `CopyFrom` | Not supported yet. Through `mon.Wrap`, batches and `CopyFrom` are counted as untracked, so the coverage report shows them. The proxy does track pipelined statements sent one by one (the extended protocol), but not several statements in one string |
| Statements sent through `tx.Raw()` | By design |
| A table alias named `old` or `new` on a write | It would clash with `RETURNING old.x` |
| Queries that use custom result formats (`pgx.QueryResultFormats`) | The formats would not cover the hidden columns |
| Table names without a schema, on a connection with another `search_path` than the one IsoWatch read the tables with | The name can mean another table there, for example with one schema per tenant. `schema.table` is always tracked |

## Anomalies it cannot see yet

* **Most phantoms.** A row that another transaction was inserting (or changing so that it matches) is invisible to a read by condition. IsoWatch sees this only for **aggregates**, for **inserts guarded by `NOT EXISTS`**, and for **a check followed by an insert** in the same transaction (see "Reads by condition" and "Check, then insert" below), and only once some read of the same condition lists that row while its writer is still in the window. A count that includes its own new row, as Gitea's comment count does, is enough, and so is an insert's own new row. Not seen yet:
  * a check, then an insert, where the `INSERT` was prepared through `database/sql` (`db.Prepare`), whose SQL cannot change, or where the check has parameters and the `INSERT` goes through the proxy in the simple query protocol, which cannot carry them;
  * a check followed by an `UPDATE` that moves a row into the checked condition, instead of an `INSERT`;
  * `EXISTS (...)` anywhere but as an output of a `SELECT` without `FROM`, `NOT EXISTS` under `OR` or correlated with the outer query, and an insert of a row that does not match its own `NOT EXISTS` condition when nothing else lists that row;
  * in an aggregate over a join, rows added to the joined table (only the driving table's condition is followed, see "Aggregates over a join");
  * a missed row that no read of the same condition ever lists, for example when nobody counts again after the insert.
* **Anomalies across separate transactions** of one request are only found with `group_by: trace` in the collector, or `checker.ByTrace` in your app. By default each database transaction is checked on its own.
* **Very long transactions.** Transactions are forgotten after the window (2 minutes by default). A cycle with a transaction older than that is missed. Set the window longer than your longest transaction. With `group_by: trace`, a request that runs longer than the window (a worker that keeps one trace open) keeps only its transactions from the last window.
* **Transactions that read very many rows.** A transaction records at most `Config.MaxReads` rows as read (10,000 by default). A race on a row past that limit is missed. `mon.Stats().ReadsCut` counts these transactions; set `MaxReads: -1` for no limit.
* **Transactions linked to very many others.** When a transaction arrives, IsoWatch looks for cycles through it. Cycles of two transactions (most lost updates and write skews) are always found. Longer cycles get a search budget of 16 times `MaxVisit` steps per transaction, so for a transaction linked to thousands of others (for example a long report that commits after others changed what it read) some longer cycles can be missed.
* **The first occurrence.** IsoWatch has to see an anomaly before it can report it or protect against it, so the first one always happens. Run it in staging and load tests too, so most problems are found before production.

## Aggregates

An aggregate over one watched table, like `SELECT count(*) FROM doctors WHERE on_call`, is tracked by adding one hidden column: a subquery with the same `FROM` and `WHERE` that lists the version of every row the aggregate read. It is part of the same statement, so PostgreSQL runs it on the same snapshot. An aggregate over two tables joined by an inner join is tracked too, see "Aggregates over a join".

An aggregate over other joins (`LEFT`, `RIGHT`, `FULL`, `USING`, `NATURAL`, three or more tables, or a subquery next to a watched table in `FROM`) gets one list for each watched table directly in its `FROM`: the rows of that table that its `FROM` and `WHERE` give, each once. These are recorded as plain reads, without a condition, so a row another transaction was inserting is not seen there. The tables inside a subquery are not followed.

That is only safe when running the `FROM` and `WHERE` twice gives the same rows, so these shapes stay untracked:

* aggregates over only a subquery, or over a join with its own alias,
* `FILTER (WHERE ...)`, which reads rows it then ignores,
* a volatile function (`random()`, `nextval()`, `clock_timestamp()`, ...) anywhere in the query,
* `DISTINCT` and window functions.

The hidden column lists the matching rows, but at most one more than `Config.MaxReads` (10,001 by default): the list is picked with `LIMIT`, so PostgreSQL stops early. A `count(*)` over a big table then costs about the same as without IsoWatch, plus up to about 350 KB of hidden column. Rows past the limit are not tracked, and the transaction is counted in `mon.Stats().ReadsCut`.

## GROUP BY and HAVING

A `SELECT` with `GROUP BY` or `HAVING` returns groups, not rows, so no row can carry its own version. Without `LIMIT`, such a query reads every row its `FROM` and `WHERE` give, so IsoWatch lists them the same way as for an aggregate: one hidden column with a copy of the `FROM` and `WHERE`, and the snapshot when the condition can be used (see "Reads by condition"). The list is the same for every group, so it is sent only in the first row of the result (`CASE WHEN row_number() OVER () = 1 THEN ... END`), and PostgreSQL builds it once.

Not tracked: `GROUP BY` with `LIMIT` or `OFFSET` (PostgreSQL may stop before it read every row, so a copy could list rows that were never read), and with `DISTINCT`, `FILTER`, a window function or a volatile function.

## WITH queries

A `WITH` query (`WITH x AS (...) SELECT ...`) is tracked in two ways:

* **The main query** is tracked as if the `WITH` were not there, when it would be tracked on its own. A table whose name is also the name of a `WITH` query is not matched, since there the name means the `WITH` query.
* **An `INSERT`, `UPDATE` or `DELETE` inside `WITH`** on a watched table gets the usual hidden `RETURNING` columns. The main query then lists the rows it wrote, in one more hidden column: `(SELECT json_agg(...) FROM x)`. PostgreSQL always runs such a write to the end, even when the main query reads none of its rows, so the list is exact. This is how Listmonk writes most of its changes, for example `WITH sub AS (INSERT INTO subscribers ... RETURNING id) INSERT INTO subscriber_lists ...`.

Not tracked:

* **Reads inside a `WITH` query** (`WITH x AS (SELECT ... FROM accounts)`). PostgreSQL can push the main query's conditions into it, so it may read fewer rows than a copy of it would list. Listing a read that did not happen could report an anomaly that did not happen, so these reads are left out. A statement whose main query reads only such `WITH` queries is counted as untracked, with the reason "WITH query".
* **A write inside `WITH` whose rows the main query reads with `*`** (`SELECT * FROM x`, `x.*`, or `x` as a whole row): the hidden columns would show up in those rows. The write is run unchanged and not recorded, while the rest of the statement is still tracked and counted as tracked.
* `WITH RECURSIVE`, and a `WITH` inside a `WITH` query.

## Reads by condition

When an aggregate's `WHERE` clause chooses the same rows in every session, IsoWatch also records the statement's snapshot (`pg_current_snapshot()`, one more hidden column) and names the condition by a hash of its SQL and parameter values. The checker then finds rows the read could not see (see [How it works](how-it-works.md#5b-a-count-that-missed-a-row-phantoms)).

A condition is used only when it has one watched table in `FROM` and a `WHERE` clause made of:

* columns of that table: a bare column name must be one of the table's columns, since otherwise it may come from an outer query; a qualified one must use the table's own name or alias,
* parameters and constants, comparisons, `AND`, `OR`, `NOT`, `IN`, `LIKE`, `BETWEEN`, `IS NULL`, `CASE` and `COALESCE`,
* casts to simple types (numbers, text, `bool`, `uuid`, `bytea`), and a short list of functions that always give the same result (`lower`, `upper`, `length`, `abs`, `substr` and similar).

Anything else keeps the old tracking (the rows are still recorded as reads, without the condition): `now()`, `CURRENT_DATE` and other time functions, casts to dates or times (`'today'::date`), other functions, subqueries, and tables with row level security on (the same condition can mean different rows for different users). Inside an `UPDATE` or `DELETE`, an aggregate subquery that breaks these rules is not tracked at all, because it may depend on the row being updated. Neither is one with `LIMIT`, `GROUP BY` or `DISTINCT`.

Two reads only count as the same condition when the SQL and the values match exactly. `issue_id = 5` and `issue_id = $1` with 5, or the same value sent as text by one client and as binary by another, are two conditions. That can only hide a phantom, never invent one.

### Inserts guarded by NOT EXISTS

```sql
INSERT INTO booking (room, day, who)
SELECT $1, $2, $3
WHERE NOT EXISTS (SELECT 1 FROM booking WHERE room = $1 AND day = $2)
```

Two of these at the same time both find nothing and both insert: a double booking. The `NOT EXISTS` is a read by condition with the same rules as above. A row is returned only when the check found nothing, so its list holds no rows of the table. It holds the new row itself when the new row matches the condition, which `RETURNING` checks again on `new.*`. That is how each transaction's check is shown to have missed the other's row. Only a `NOT EXISTS` that is a top level condition of the `INSERT`'s `WHERE` (joined by `AND`) is followed, over one watched table, without `OFFSET`, `GROUP BY`, `DISTINCT` or `FOR UPDATE`; `LIMIT 1` is fine. A unique index on the condition's columns is still the real fix.

**Cost.** For an aggregate subquery inside an `UPDATE` or `DELETE`, a copy of it runs once more in `RETURNING` to list the rows it read, so the count is computed twice. A guarded insert only checks its condition once more on its own new row. On an indexed condition (like `issue_id = $1`) that is cheap; on a count over many rows it doubles that work.

### Check, then insert

```sql
SELECT id FROM booking WHERE room = $1 AND day = $2   -- finds nothing
INSERT INTO booking (room, day, who) VALUES ($1, $2, $3)
```

The same double booking, in two statements. The `SELECT` is a read by condition, but when it finds nothing there is no row to carry its snapshot, and no later read shows that the other transaction's row matches. So the `INSERT` carries both: when a transaction inserts into a table it read by a condition earlier, IsoWatch adds to the `INSERT`'s `RETURNING` the earlier condition, checked on `new.*`, and the snapshot. The condition's values are sent again as extra parameters. Each new row that matches is recorded as the check's own row, and the check gets the `INSERT`'s snapshot.

That snapshot is taken after the check, which is safe: a transaction it shows as still running was also running (or had not started) when the check ran. But it can miss a race. When the other transaction commits between this one's check and its insert, the later snapshot sees it as committed, and the race is not reported. Spread over 4 ms, 3 of 92 double bookings were missed this way ([Results](results.md#check-then-insert-a-double-booking)). An aggregate check (`count(*)`, or `SELECT EXISTS (...)`) has its own snapshot and does not have this gap.

The proxy does the same. It remembers the checks as it sends them. In the simple query protocol the `INSERT` goes out as new SQL. In the extended protocol it goes out through a hidden prepared statement, `__isowatch_check`, which the proxy closes and prepares again before every such `INSERT`, so it never goes stale. The `Bind` gets the check's values after the app's. The app's own prepared statement is not touched, and it gets the same replies as without the proxy, byte for byte.

Which reads count as a check:

* a `SELECT` of one watched table, an aggregate over one, or `SELECT EXISTS (SELECT ... FROM one watched table WHERE ...)`, with a condition that follows the rules above and does not pin the whole primary key (an insert of the same key fails on the key instead). `LIMIT` with a constant of at least 1 and `FOR UPDATE` are fine; `OFFSET`, `LIMIT $1` and `SKIP LOCKED` are not, because an empty result then does not mean that no row matches;
* one of the last 8 such reads of the transaction;
* with values that are plain values (numbers, text, `bool`, `time.Time` and similar, and slices of them like `[]byte` or `[]int`, which are copied). A pointer could be changed by the app before the insert, so a read that uses one is not kept;
* with a condition IsoWatch can check on the new row without any chance of an error, because the check runs inside your `INSERT`. Allowed: `=`, `<>`, `<`, `<=`, `>`, `>=`, `IN`, `BETWEEN`, `IS NULL`, `IS TRUE`, `IS DISTINCT FROM`, `= ANY(...)`, of a column (or `lower`, `upper`, `btrim` and `length` of one) and a parameter, a constant or another column, joined by `AND`, `OR` and `NOT`. Not allowed: arithmetic, casts of columns, casts to `float`, and `LIKE` (a pattern that ends with the escape character fails on some rows, and a check that found nothing never met one).

A read that did not decide the insert is reported too: reading the chat's messages, then posting one, while someone else does the same at once, is a write skew that `SERIALIZABLE` would reject. A unique index (or an exclusion constraint) over the checked columns is the usual fix for a real double booking.

**Cost.** An `INSERT` after such a read returns one more short column per check and the snapshot. We measured no difference on a check plus insert transaction (about 0.5 ms either way, within the noise). Every other statement is unchanged; a `SELECT` that can be a check is remembered with a copy of its values.

Conditions are compared as text written in one form: `SELECT 1 FROM schema.table WHERE ...`, with the table's own name or alias taken off its columns. So `FROM comment c WHERE c.issue_id = $1` and `FROM comment WHERE issue_id = $1` are the same condition.

## Aggregates over a join

An aggregate over two watched tables joined by an inner join (`FROM a JOIN b ON ...` or `FROM a, b WHERE ...`), like Gitea's closed-issue count per label:

```sql
SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id
WHERE issue_label.label_id = $1 AND issue.is_closed = true
```

is followed from one of the two tables, the **driving table**:

* The driving table's own conditions (`label_id = $1`) are a read by condition, with the same rules as above. So a row added to it at the same time (a label put on another closed issue) is found. Its condition has the same text as a plain count over that table, so Gitea's `num_issues` count and its `num_closed_issues` join share evidence.
* The rows of the other table that the driving rows join to are recorded as plain reads, **without** that table's own conditions (`is_closed`). The count depends on every one of them: closing one of those issues changes it. So an issue another transaction closed at the same time is a row the count read and that changed.

The driving table is the one whose own conditions compare a column to a value (`label_id = $1`), when only one does. When both or neither do, and exactly one table is joined on its whole primary key (`issue.id`), the other table drives, as each of its rows finds at most one row of that table. Otherwise it is the first table in `FROM`. Every column must be known to belong to one of the two tables (a bare name must be a column of exactly one of them), and at least one condition must use both tables.

Not followed: rows added to the other table (a new issue that joins an existing label row), and rows of the other table that change so that they join a driving row for the first time. Both can only hide an anomaly. A join adds two hidden lists, and the joined list is picked with `DISTINCT`, so the join runs once more without the other table's conditions.

## Protection

* It only protects **named** transactions (`capture.WithName`), and only the names that took part in an anomaly IsoWatch saw. Other code that could race is not protected.
* It works when checking inside the app (`CheckerSink`), or from the collector through a shared table that the apps read (`protection` in the collector config and `Config.ProtectionStore` in the app, see [Protection from the collector](collector.md#protection-from-the-collector)). The proxy does not protect.
* Only `Do` and `DoSQL` retry. If you use `Begin` (or `db.BeginTx` with `database/sql`) with a protected name, the transaction runs at SERIALIZABLE but you must handle error 40001 yourself.
* Retried transactions run your function again. Do not send emails, charge cards or call other services inside it before the commit.
* On very hot rows, protection means waiting and retries. In the tests (16 workers on one row) it was about 1 to 2 retries per transaction. `Do` retries a protected transaction up to `Config.MaxRetries` times (20 by default), waiting a little longer each time (up to 64 ms, with jitter). In a worst case test, 16 workers updating one row with no pause, 1 of 5,120 protected transactions still failed after 20 retries and returned PostgreSQL's error 40001 to the caller. Raise `MaxRetries` if your rows are that hot; a longer wait between retries did not help and made the slowest transactions up to 4 times slower.
* Without a `ProtectionStore`, protection lives in memory: a restart forgets it, and each replica only protects what its own checker saw. With a store, every replica reads the same list and it survives restarts (see [Running in production](production.md#2-share-protection-across-replicas)).

## Names that change their meaning

IsoWatch knows the `search_path` of every connection, because PostgreSQL 18 reports each change. In three rare cases a table name without a schema means another table and PostgreSQL does not say so. IsoWatch then rewrites the statement for the watched table. If the other table does not have the same key columns, the statement fails with `column ... does not exist`; if it does, its rows are recorded under the watched table's name.

* **A temporary table with the name of a watched table.** PostgreSQL looks at temporary tables first.
* **`SET ROLE`** to a role that has a schema named like itself, with `"$user"` in the `search_path` (it is there by default).
* **A function that changes `search_path` inside**, sent through the proxy in one batch with the statements that depend on it. When the function runs in a round trip of its own, or the SQL itself says `search_path` or `set_config`, IsoWatch follows it.

If your app does one of these, write the schema in the SQL (`public.accounts`), or leave that table out with `ExcludeTables` (`-exclude` in the proxy).

## Things to know

* **"Anomaly" means the history was not serializable.** Some apps accept that on purpose (for example "last write wins" for a profile picture). The alert is still correct, but you may decide it is fine.
* **Apps that lock with their own mechanism** (Redis locks, advisory locks, version checks in code) may look anomalous at the SQL level even when the app is safe. Research shows this is common. Use `IgnoreNames` or `IgnoreTables` for those.
* **Read-only checks of your own writes** are ignored, which is correct: reading your own write is not a dependency.
* **The collector logs** only the first few identical messages per second by default. The example config turns that off. The `isowatch.anomaly` spans are never sampled.
* **Overhead.** Each tracked statement returns a few extra small text columns (aggregates also run their condition a second time, see "Reads by condition"). In local tests this added about 20 to 55 microseconds per transaction. Measure it in your own setup.
