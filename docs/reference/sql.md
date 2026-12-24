# Which SQL it can follow

IsoWatch adds a few columns to your SQL. If it is not sure that this is safe, it runs your SQL unchanged and does not check it.

To see which of your own statements are not checked, print the [report](../adopting.md#4-check-what-isowatch-can-see).

## It follows

- `SELECT`, `INSERT`, `UPDATE` and `DELETE` on watched tables
- `INSERT ... ON CONFLICT`
- joins between tables
- `FOR UPDATE`
- `count(*)`, `sum(...)` and similar, also with `GROUP BY`
- `INSERT`, `UPDATE` and `DELETE` inside a `WITH` query
- prepared statements

## It does not follow

These still work as always. IsoWatch just does not check them.

- `SELECT DISTINCT` and window functions
- `UNION`, `INTERSECT`, `EXCEPT`, `VALUES` and `SELECT INTO`
- `GROUP BY` with `LIMIT`, `OFFSET`, `DISTINCT` or `FILTER`
- counts with `FILTER`, or with functions like `random()`
- reads inside a `WITH` query, and `WITH RECURSIVE`. [See below](#with-queries)
- several statements in one string, `SendBatch`, `CopyFrom` and `COPY`
- SQL sent with `tx.Raw()`
- a write that uses `old` or `new` as a table alias
- pgx queries with `QueryResultFormats`

Some statements are followed only in part:

| SQL | What is followed |
|---|---|
| `INSERT ... SELECT`, `UPDATE ... FROM`, `DELETE ... USING`, `MERGE` | the write, but not the rows that it reads from other tables |
| tables inside a subquery | only a count inside an `UPDATE` or `DELETE`, and `NOT EXISTS` in an `INSERT` |
| a table name without its schema, if the connection has a different `search_path` | nothing. Write `public.accounts` instead, and it is followed |

## WITH queries

- An `INSERT`, `UPDATE` or `DELETE` inside `WITH` is followed.
- A `SELECT` inside `WITH` is not. PostgreSQL may read fewer rows there than the SQL says, and that could give a false alert.
- If the main query reads the result with `*`, the write inside `WITH` is not followed either.

## Searches that can miss a new row { #reads-by-condition }

IsoWatch can prove that you [missed a new row](../concepts/phantoms.md#how-isowatch-sees-a-missing-row), but only in these cases:

- a `count(*)` or another sum over rows
- an `INSERT ... WHERE NOT EXISTS (...)`
- a `SELECT` that finds nothing, followed by an `INSERT` in the same transaction
- `SELECT EXISTS (...)`

The `WHERE` must be simple. It can use:

- columns of one watched table, compared with values: `=`, `<`, `>`, `IN`, `LIKE`, `BETWEEN`, `IS NULL`
- `AND`, `OR` and `NOT`
- simple functions such as `lower` and `length`

It cannot use:

- `now()` and other time functions, or casts to a date
- subqueries, or your own functions
- tables with row level security

??? note "Exact rules for a search followed by an insert"

    - IsoWatch remembers the last 8 searches of a transaction.
    - `LIKE`, math and casts of columns are not allowed here, because the search runs again inside your `INSERT` and must never fail.
    - The values must be plain: numbers, text, booleans, times, or lists of them. Pointers are not used.
    - A search for a full primary key is not used. The key itself already stops a second row.
    - `OFFSET`, `LIMIT $1` and `SKIP LOCKED` are not allowed. `LIMIT 1` and `FOR UPDATE` are fine.
    - It does not work if the `INSERT` was prepared with `db.Prepare` in `database/sql`.
    - It does not work for an `UPDATE` that moves a row into your search.
    - Through the proxy, a search with parameters does not work in the simple query protocol.

??? note "Exact rules for NOT EXISTS"

    - It must stand alone in the `WHERE`, or be joined with `AND`.
    - It must read one watched table, without `OFFSET`, `GROUP BY`, `DISTINCT` or `FOR UPDATE`.
    - It cannot use columns of the outer query.

??? note "When two searches count as the same"

    The SQL and the values must match exactly. `issue_id = 5` and `issue_id = $1` with the value 5 are two different searches. This can hide a
    problem, but never invent one.

## Counts over two tables

A count over two tables with an inner join is followed. For example, the number of closed issues with a label:

```sql
SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id
WHERE issue_label.label_id = $1 AND issue.is_closed = true
```

IsoWatch sees:

- a new row in the first table (`issue_label`)
- a change to an issue that has this label

It does not see:

- a new row in the second table (`issue`)
- a row in the second table that starts to match

With three or more tables, or an outer join, only changes to existing rows are seen.

??? note "Which table is the first one"

    1. If only one table is compared with a value (`label_id = $1`), it is that one.
    2. If not, and only one table is joined on its full primary key (`issue.id`), it is the **other** one.
    3. If not, it is the first table after `FROM`.

## Large results

One transaction records at most 10,000 rows. Rows after that are not checked. You can change this with `MaxReads` in Go. `mon.Stats().ReadsCut`
shows how often it happened. In the JSON of `/coverage` it is `reads_cut`, under `stats`.
