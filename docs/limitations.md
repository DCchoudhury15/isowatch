# Limitations

!!! abstract "In short"

    IsoWatch can **miss** a race. It does not report one that did not happen, because every link in
    an alert comes from version numbers that PostgreSQL gave. This page lists what it cannot see,
    and what you can do about it.

One rule explains most of this page: **if IsoWatch is not sure that it can change a statement safely, it
runs the statement exactly as you wrote it, and does not follow it.** A wrong change could make your
query fail and abort your transaction. That would be worse than a missed race.

## What it cannot see, and what to do

| It cannot see | What to do |
|---|---|
| The **first** time a race happens, before it happens | Run IsoWatch in [tests](testing.md) and load tests too |
| Statements it [runs unchanged](#statements-that-are-run-unchanged), such as `SELECT DISTINCT` | Look at the [coverage report](adopting.md#4-check-what-isowatch-can-see). Write the statement in a simpler form if it is on a path that can race |
| SQL that does not go through IsoWatch | Use `mon.Wrap(pool)`, `mon.Do`, `mon.Begin`, `mon.WrapConnector` or the [proxy](proxy.md) everywhere |
| A read in one transaction and the write in a later one | Check by request: `checker.ByTrace`, or `group_by: trace` in the [collector](collector.md) |
| Transactions that run longer than the window (2 minutes) | Set a longer [window](concepts/anomalies.md#memory) |
| Tables created after the start | Run your migrations first, then start IsoWatch |
| Views, partitioned tables, tables without a primary key | They cannot be watched. See [What you need](#what-you-need) |
| A new row, when the read is not a count, a `NOT EXISTS` or a [check before an insert](#check-then-insert) | Use a unique index or an exclusion constraint where only one row may exist |
| More than 10,000 rows read by one transaction | Raise `Config.MaxReads` |
| Locks outside of SQL, such as a lock in Redis | You can get alerts for code that is safe. [Ignore](concepts/anomalies.md#ignore-what-you-accept) those names |

## What you need

- **PostgreSQL 18 or newer.** IsoWatch needs `RETURNING old.xmin`, which is new in version 18. On an older
  server `capture.New` returns an error.
- **Go with pgx v5 or `database/sql`**, or any language through the [proxy](proxy.md). For `database/sql` this
  means pgx's own driver, lib/pq, and libraries on top such as GORM and sqlx.
- **Plain tables with a primary key.** If you list a view or a partitioned table, IsoWatch refuses to start.
  With `WatchAll` it skips them, and lists them in `mon.SkippedTables()`.

Four things to know about the setup:

- **Tables are looked up once, at the start.** A table that is created later is not watched until the next
  start. Its statements count as "no watched table".
- **SQL that does not go through IsoWatch is not seen**, and it is not in the coverage report either. This
  includes statements on the plain pool.
- **With `database/sql`, do not send `BEGIN`, `COMMIT` or `ROLLBACK` as SQL text.** IsoWatch then stops following
  that connection. See
  [Or wrap a database/sql connector](adopting.md#or-wrap-a-databasesql-connector-gorm-sqlx-libpq).
- **Copies of one database need a name each.** A cluster made from a disk snapshot, `pg_basebackup` or a
  promoted replica has the same system identifier, and the same `xmin` on old rows. If both send to one
  collector, set `Config.Source` (or `-source` in the proxy). See
  [Several databases](production.md#3-several-databases).

## Statements that are run unchanged

These work as always, but IsoWatch does not follow them.

| Statement | Why |
|---|---|
| `SELECT` with `DISTINCT` or a window function | One more column would change the result |
| `GROUP BY` or `HAVING` with `LIMIT`, `OFFSET`, `DISTINCT`, `FILTER`, a window function or a volatile function | See [GROUP BY and HAVING](#group-by-and-having) |
| Some counts and sums: over only a subquery, over a join with its own alias, with `FILTER`, or with a volatile function such as `random()` | See [Aggregates](#aggregates) |
| Reads inside a `WITH` query, and `WITH RECURSIVE` | See [WITH queries](#with-queries) |
| `UNION`, `INTERSECT`, `EXCEPT`, `VALUES`, `SELECT INTO` | Kept simple on purpose |
| Watched tables inside a subquery, or behind a join that has its own alias | Only tables directly in `FROM` are followed, also in plain joins. The exceptions are in the note below |
| The rows **read** by `INSERT ... SELECT`, `UPDATE ... FROM`, `DELETE ... USING`, or the source of a `MERGE` | The write is followed, the extra read is not |
| Several statements in one string, `SendBatch`, `CopyFrom` | Not supported yet |
| Statements sent through `tx.Raw()` | On purpose |
| A write with a table alias named `old` or `new` | It would clash with `RETURNING old.xmin` |
| Queries with their own result formats (`pgx.QueryResultFormats`) | The formats would not fit the extra columns |
| A table name without its schema, on a connection with a different `search_path` | The name can mean another table there, for example with one schema for each customer. `schema.table` is always followed |

??? note "Subqueries that are followed"

    Two kinds of subquery are followed, if they meet the rules in
    [Reads by condition](#reads-by-condition):

    - a count or sum in the `SET` or `WHERE` of an `UPDATE`, or in the `WHERE` of a `DELETE`,
    - a `NOT EXISTS` that guards an `INSERT ... SELECT`.

??? note "Batches, CopyFrom and the proxy"

    Through `mon.Wrap`, batches and `CopyFrom` are counted as untracked, so you see them in the coverage report.

    The proxy follows pipelined statements that are sent one by one (the extended protocol). It does not
    follow several statements in one string.

## Anomalies it cannot see yet

### Rows that were just added

A row that another transaction is adding is not in your result. The same is true for a row that is being
changed so that it now fits your condition. IsoWatch finds this in three cases only:

- a **count or another aggregate**,
- an **insert guarded by `NOT EXISTS`**,
- a **check followed by an insert** in the same transaction.

And it needs proof that the row fits: some read of the same condition must list the row while its writer is
still in the window. A count that includes its own new row is enough, and so is the new row of an insert.
[Counts and double bookings](concepts/phantoms.md) explains how this works.

Not found yet:

- a check, then an insert, where the `INSERT` was prepared with `db.Prepare` in `database/sql`. Its SQL cannot be
  changed any more,
- a check with parameters through the proxy in the simple query protocol, which cannot carry them,
- a check, then an `UPDATE` that moves a row into the checked condition,
- `EXISTS (...)` anywhere but in the output of a `SELECT` without `FROM`,
- `NOT EXISTS` under an `OR`, or one that uses columns of the outer query,
- an insert of a row that does not fit its own `NOT EXISTS` condition, when no other read lists that row,
- rows added to the second table of a [join](#aggregates-over-a-join),
- a missed row that no read of the same condition ever lists, for example when nobody counts again.

### Several transactions of one request

By default each database transaction is checked on its own. If a request reads in one transaction and writes in
the next one, use `group_by: trace` in the collector, or `checker.ByTrace` in your app.

### Very long transactions

Transactions are forgotten after the window, 2 minutes by default. A circle with an older transaction is
missed. Make the window longer than your longest transaction.

With `group_by: trace`, a request that runs longer than the window (for example a worker that keeps one trace
open) keeps only its transactions from the last window.

### Transactions that read very many rows

One transaction records at most `Config.MaxReads` rows as read, 10,000 by default. A race on a later row is missed.
`mon.Stats().ReadsCut` counts these transactions. `MaxReads: -1` means no limit.

### Transactions linked to very many others

Circles of two transactions are always found. Most lost updates and write skews are circles of two.

The search for longer circles has a limit: 16 times `MaxVisit` steps for each transaction. A transaction that is
linked to thousands of others can reach it. An example is a long report that commits after many of its rows have
changed. Then some longer circles can be missed.

### The first time

IsoWatch has to see a race before it can report it or protect against it. So the first one always happens. Run
it in staging and in load tests, and most races are found before production.

## Aggregates

A `count(*)`, a `sum` or another aggregate over one watched table is followed with one more column. It lists the version of
every row that was read, from a copy of the same `FROM` and `WHERE`. It is part of the same statement, so PostgreSQL
runs it on the same snapshot. [Row versions](concepts/row-versions.md#statements-that-do-not-return-the-rows-they-read)
shows the SQL.

This is only safe if the copy finds the same rows. So these are left alone:

- an aggregate over only a subquery, or over a join with its own alias,
- `FILTER (WHERE ...)`, which reads rows and then leaves them out,
- a volatile function (`random()`, `nextval()`, `clock_timestamp()` and others) anywhere in the query,
- `DISTINCT` and window functions.

**Big tables.** The list stops at one row more than `Config.MaxReads` (10,001 by default), so PostgreSQL can stop early. A
`count(*)` over a big table costs about the same as without IsoWatch, plus up to about 350 KB for the list. Rows past
the limit are not followed, and `mon.Stats().ReadsCut` counts the transaction.

**Joins.** Two tables with an inner join have [their own section](#aggregates-over-a-join). Every other join gets one
list for each watched table that is directly in `FROM`: `LEFT`, `RIGHT`, `FULL`, `USING`, `NATURAL`, three or more tables, or
a subquery next to a watched table. These lists are plain reads. A row that is being added is not found there, and tables
inside the subquery are not followed.

## GROUP BY and HAVING

Such a query returns groups, not rows, so no row of the result can carry a version. Without `LIMIT` it reads every row
of its `FROM` and `WHERE`. So IsoWatch lists them, the same way as for an aggregate, and adds the snapshot if the
[condition can be used](#reads-by-condition).

The list is the same for every group. It is sent only in the first row of the result, and PostgreSQL builds it once.

Not followed:

- `GROUP BY` with `LIMIT` or `OFFSET`. PostgreSQL may stop before it has read every row, so a copy could list rows that
  were never read,
- `GROUP BY` with `DISTINCT`, `FILTER`, a window function or a volatile function.

## WITH queries

Two parts of a `WITH` query (`WITH x AS (...) SELECT ...`) are followed:

- **The main query**, as if the `WITH` were not there. A table with the same name as a `WITH` query is not matched, because
  the name then means the `WITH` query.
- **An `INSERT`, `UPDATE` or `DELETE` inside the `WITH`.** It gets the usual extra columns, and the main query lists the rows it
  wrote. PostgreSQL always runs such a write to its end, so the list is exact.

Listmonk writes most of its changes this way, for example
`WITH sub AS (INSERT INTO subscribers ... RETURNING id) INSERT INTO subscriber_lists ...`.

Not followed:

- **Reads inside a `WITH` query**, as in `WITH x AS (SELECT ... FROM accounts)`. PostgreSQL may use conditions of the main query
  there and read fewer rows. A copy would then list rows that were never read, and that could give a false alert. If a main
  query reads only such `WITH` queries, the whole statement counts as untracked, with the reason "WITH query".
- **A write inside `WITH` that the main query reads with `*`** (`SELECT * FROM x`, `x.*`, or `x` as a whole row). The extra
  columns would show up there. The write runs unchanged and is not recorded. The rest of the statement is
  followed, and the statement counts as tracked.
- `WITH RECURSIVE`, and a `WITH` inside a `WITH`.

## Reads by condition

To find a [row that was missed](concepts/phantoms.md), IsoWatch must know that a condition chooses the **same rows in
every session**. Only then can it compare the reads of two transactions.

A condition is used when the query has one watched table in `FROM`, and a `WHERE` made only of these:

- columns of that table. A name without a table must be one of its columns, because it could belong to an outer
  query. A name with a table must use the table's own name or alias,
- parameters and constants, comparisons, `AND`, `OR`, `NOT`, `IN`, `LIKE`, `BETWEEN`, `IS NULL`, `CASE` and `COALESCE`,
- casts to simple types: numbers, text, `bool`, `uuid`, `bytea`,
- a short list of functions that always give the same result, such as `lower`, `upper`, `length`, `abs` and `substr`.

With anything else, the rows are still recorded as normal reads, but a missed row is not found:

- `now()`, `CURRENT_DATE` and other time functions,
- casts to dates or times, such as `'today'::date`,
- other functions, and subqueries,
- tables with row level security. The same condition can mean different rows for different users.

**Inside an `UPDATE` or `DELETE`** the rule is stricter. An aggregate subquery that breaks these rules is not followed at
all, because it may depend on the row that is being changed. The same goes for one with `LIMIT`, `GROUP BY` or
`DISTINCT`.

??? note "When two conditions are the same"

    The SQL and the values must match exactly. `issue_id = 5` and `issue_id = $1` with the value 5 are two conditions. So
    are the same values sent as text by one client and as binary by another. This can hide a missed row. It can never
    invent one.

    Before they are compared, all conditions are written in one form: `SELECT 1 FROM schema.table WHERE ...`, without
    the table's own name or alias in front of the columns. So `FROM comment c WHERE c.issue_id = $1` and
    `FROM comment WHERE issue_id = $1` are the same.

### Inserts guarded by NOT EXISTS

```sql
INSERT INTO booking (room, day, who)
SELECT $1, $2, $3
WHERE NOT EXISTS (SELECT 1 FROM booking WHERE room = $1 AND day = $2)
```

Two of these at once can both insert. The `NOT EXISTS` is a read by condition, with the rules above. When it lets a row
in, it has found nothing, so its list is empty. IsoWatch checks the condition again on the **new** row, and if it
fits, the new row goes on the list.

It is followed only when

- the `NOT EXISTS` is at the top level of the `WHERE`, joined with `AND`,
- it reads one watched table,
- it has no `OFFSET`, `GROUP BY`, `DISTINCT` or `FOR UPDATE`. `LIMIT 1` is fine.

A unique index on the columns of the condition is still the real fix.

### Check, then insert

```sql
SELECT id FROM booking WHERE room = $1 AND day = $2   -- finds nothing
INSERT INTO booking (room, day, who) VALUES ($1, $2, $3)
```

The `INSERT` carries the earlier condition and a snapshot.
[Counts and double bookings](concepts/phantoms.md#check-then-insert) shows how. This section has the limits.

**It can miss a race.** The snapshot is taken at the insert, not at the check. If the other transaction commits between
your check and your insert, the snapshot already sees it, and the race is not reported. When the starts were spread over
4 ms, 3 of 92 double bookings were missed this way ([Results](results.md#check-then-insert-a-double-booking)). A check with
`count(*)` or `SELECT EXISTS (...)` has its own snapshot and does not have this gap.

**Which reads count as a check:**

- a `SELECT` from one watched table, an aggregate over one, or `SELECT EXISTS (SELECT ... FROM one watched table WHERE ...)`,
- with a condition that follows [the rules above](#reads-by-condition) and does not fix the whole primary key. An insert of
  the same key fails on the key anyway,
- one of the last 8 such reads of the transaction,
- `LIMIT` with a constant of at least 1, and `FOR UPDATE`, are fine. `OFFSET`, `LIMIT $1` and `SKIP LOCKED` are not, because no
  result then does not mean that no row fits.

??? note "Which values and operators are allowed in the condition"

    **Values** must be plain: numbers, text, `bool`, `time.Time` and similar, and slices of them like `[]byte` or `[]int`, which
    are copied. Your code could change the value behind a pointer before the insert, so a read that uses a pointer is not kept.

    **The condition runs again inside your `INSERT`**, so it must never fail there. Allowed are `=`, `<>`, `<`, `<=`, `>`, `>=`, `IN`,
    `BETWEEN`, `IS NULL`, `IS TRUE`, `IS DISTINCT FROM` and `= ANY(...)`, joined by `AND`, `OR` and `NOT`. They compare a column (or
    `lower`, `upper`, `btrim` or `length` of one) with a parameter, a constant or another column.

    Not allowed are arithmetic, casts of columns, casts to `float`, and `LIKE`. A `LIKE` pattern that ends with the escape
    character fails on some rows, and a check that found nothing never met such a row.

??? note "How the proxy does it"

    The proxy remembers the checks as it sends them.

    - **Simple query protocol:** the `INSERT` goes out as new SQL.
    - **Extended protocol:** it goes out through a hidden prepared statement, `__isowatch_check`. The proxy closes and
      prepares it again before every such `INSERT`, so it is never out of date. The check's values are sent after your app's
      own.

    Your app's prepared statement is not touched. Your app gets the same replies as without the proxy, byte for byte.

**A read that did not decide the insert is reported too.** Reading the messages of a chat and then posting one, while
somebody else does the same, is a write skew. SERIALIZABLE would reject it.

### What it costs

- **A count inside an `UPDATE` or `DELETE` runs twice**: a copy of it lists the rows. With an index on the condition (like
  `issue_id = $1`) that is cheap. For a count over many rows, it doubles the work.
- **A guarded insert** checks its condition once more, only on its own new row.
- **An insert after a check** returns one more short column for each check, and the snapshot. We measured no difference for a
  check and an insert: about 0.5 ms for the transaction, with and without. A `SELECT` that can be a check is
  remembered with a copy of its values.

## Aggregates over a join

An aggregate over two watched tables with an inner join is followed (`FROM a JOIN b ON ...` or `FROM a, b WHERE ...`). For
example Gitea's count of closed issues for a label:

```sql
SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id
WHERE issue_label.label_id = $1 AND issue.is_closed = true
```

The two tables are treated differently. One of them is the **driving table**, here `issue_label`:

| Table | How it is followed | What is found |
|---|---|---|
| The driving table | its own conditions (`label_id = $1`) are a [read by condition](#reads-by-condition) | a row that is added at the same time |
| The other table | the rows that the driving rows point to are plain reads, **without** its own conditions (`is_closed`) | a change of any of those rows |

The count depends on every one of those issues, closed or not. That is why its own condition is left out.
[A count over a join](concepts/phantoms.md#a-count-over-a-join) shows such a race.

**Not found:**

- rows added to the other table, such as a new issue that fits an existing label row,
- rows of the other table that change so that they fit a driving row for the first time.

Both can only hide a race.

??? note "How the driving table is chosen"

    1. If only one table has a condition that compares a column to a value (`label_id = $1`), it is that one.
    2. If both or neither do, and exactly one table is joined on its whole primary key (`issue.id`), it is the **other** one.
       Each of its rows then finds at most one row.
    3. Otherwise it is the first table in `FROM`.

    IsoWatch must know for every column which of the two tables it belongs to. A name without a table must be a column of
    exactly one of them. At least one condition must use both tables.

??? note "What it costs, and how conditions are shared"

    A join adds two lists. The list of the other table uses `DISTINCT`, so the join runs once more, without the other
    table's conditions.

    The driving table's condition has the same text as a plain count over that table. So in Gitea, the count of all issues
    of a label and the count of its closed issues help each other: a row that one of them lists is proof for both.

## Protection

[Protection](concepts/protection.md) explains the promises and the costs. The limits in short:

- **Only names that raced are protected**, and only transactions that have a name (`capture.WithName`). Other code that could race
  is not.
- **It works in your app**, from its own checker, or from the collector through a table that the apps read. See
  [Protection from the collector](collector.md#protection-from-the-collector). The proxy does not protect.
- **Only `Do` and `DoSQL` retry.** With `Begin`, or `db.BeginTx` in `database/sql`, a protected transaction runs at SERIALIZABLE, but
  you must handle error 40001 yourself.
- **Your function can run more than once.** Do not send emails, charge cards or call other services inside it.
- **On very hot rows a transaction can run out of retries** and return error 40001. With 16 workers on one row and no pause,
  that was up to about 3 in 100 with the default of 20 retries. Raise `Config.MaxRetries` if your rows are that hot. See
  [What it costs](concepts/protection.md#what-it-costs).
- **Without a `ProtectionStore`, the list is in memory.** A restart clears it, and each replica protects only what its own
  checker saw. With a store, all replicas read one list, and it survives restarts. See
  [Share protection across replicas](production.md#2-share-protection-across-replicas).

## Names that change their meaning

A table name without a schema can mean different tables. IsoWatch follows the `search_path` of every connection, because
PostgreSQL 18 reports each change of it. In three rare cases the name means another table and PostgreSQL does not say so:

- **A temporary table with the name of a watched table.** PostgreSQL looks at temporary tables first.
- **`SET ROLE`** to a role that has a schema with its own name, with `"$user"` in the `search_path`. It is there by default.
- **A function that changes `search_path` inside**, sent through the proxy in one batch with the statements that depend on it.
  If the function runs in a round trip of its own, or the SQL itself says `search_path` or `set_config`, IsoWatch
  follows it.

!!! warning "What can go wrong then"

    IsoWatch changes the statement for the watched table. If the other table does not have the same key columns, the
    statement **fails** with `column ... does not exist`. If it does, its rows are recorded under the watched table's name.

    If your app does one of these, write the schema in the SQL (`public.accounts`), or leave the table out with
    `ExcludeTables` (`-exclude` in the proxy).

## Things to know

- **An anomaly is not always a bug.** It means that the transactions could not have run one after another. Some apps
  accept that, for example when the newest profile picture wins. The alert is still right, and you can
  [ignore](concepts/anomalies.md#ignore-what-you-accept) it.
- **Locks that PostgreSQL does not show.** Apps that use Redis locks, advisory locks or version checks in code may look
  wrong in the SQL and still be safe. Research shows that this is common. Use `IgnoreNames` or `IgnoreTables` for them.
  A lock that is held for the whole transaction gives no alert, because the transactions then run one after another.
- **Reading your own write** is not a link between transactions, so it is left out.
- **The collector's log** shows only the first few equal messages in a second, by default. The example config turns that
  off. The `isowatch.anomaly` spans are never sampled.
- **It costs a little time.** Each followed statement returns a few more short columns. In local tests that was about 20 to 55
  microseconds for each transaction. Aggregates also run their condition a second time. Measure it in your own setup.

## Where to go next

<div class="iw-next" markdown>
[Coverage report <span>Which of your statements are followed</span>](adopting.md#4-check-what-isowatch-can-see)
[Counts and double bookings <span>How a missed row is proven</span>](concepts/phantoms.md)
[Results <span>Real apps, and how much was followed</span>](results.md)
</div>
