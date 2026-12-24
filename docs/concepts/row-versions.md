# Row versions

!!! abstract "In short"

    PostgreSQL never changes a row in place. Each write makes a new version of the
    row, and each version carries the number of the transaction that wrote it.
    IsoWatch adds that number to your SQL, removes it from the result, and keeps a
    short record of what each transaction read and replaced.

## A row is a list of versions

An `UPDATE` writes a **new version** of the row. The old one stays until no
transaction needs it.

Every version has a hidden column called `xmin`. It holds the id of the transaction
that wrote this version. You can look at it yourself:

```sql
SELECT xmin, id, balance FROM accounts WHERE id = 1;
--  xmin | id | balance
--   760 |  1 |     100
```

So `xmin` tells which write produced the data you are looking at. These pages call
that number the **version**.

Here is one row during a [lost update](lost-update.md). It had three versions:

```mermaid
flowchart TB
    V1["Version 760<br/>balance 100"]:::pg
    V2["Version 761<br/>balance 150<br/>written by A"]:::a
    V3["Version 762<br/>balance 130<br/>written by B"]:::b
    A["Request A"]:::a
    B["Request B"]:::b
    V1 -->|"A replaced it"| V2
    V2 -->|"B replaced it"| V3
    A -.->|"read"| V1
    B -.->|"read"| V1
    classDef a fill:#2a2013,stroke:#f3bf73,stroke-width:1.5px,color:#f5f1f8
    classDef b fill:#12242c,stroke:#85cbe8,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

B replaced version 761, but it had only read version 760. That is all IsoWatch needs to
know. The rest of this page shows how it gets these numbers.

## What IsoWatch adds to your SQL

For each statement on a watched table, IsoWatch asks PostgreSQL for a few more columns:
the version (`xmin`) and the primary key.

=== "SELECT"

    ```sql title="Your SQL"
    SELECT balance FROM accounts WHERE id = $1
    ```

    ```sql title="What PostgreSQL gets"
    SELECT balance,
           accounts.xmin::text AS __isowatch_0,
           accounts.id::text   AS __isowatch_1
    FROM accounts WHERE id = $1
    ```

    Each row now says which version it is.

=== "UPDATE"

    ```sql title="Your SQL"
    UPDATE accounts SET balance = $1 WHERE id = $2
    ```

    ```sql title="What PostgreSQL gets"
    UPDATE accounts SET balance = $1 WHERE id = $2
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    ```

    `old` is the version you replaced. `new` is the version you made.

=== "INSERT"

    ```sql title="Your SQL"
    INSERT INTO accounts (id, balance) VALUES ($1, $2)
    ```

    ```sql title="What PostgreSQL gets"
    INSERT INTO accounts (id, balance) VALUES ($1, $2)
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    ```

    There is no old row, so the `old` columns are `NULL`. With `ON CONFLICT ... DO
    UPDATE` they hold the row that was there.

=== "DELETE"

    ```sql title="Your SQL"
    DELETE FROM accounts WHERE id = $1
    ```

    ```sql title="What PostgreSQL gets"
    DELETE FROM accounts WHERE id = $1
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    ```

    There is no new row, so the `new` columns are `NULL`.

If your statement already has a `RETURNING`, the extra columns go after yours.

`RETURNING old.xmin` is new in PostgreSQL 18. It says exactly which version a write
replaced. This is why IsoWatch needs PostgreSQL 18.

### Statements that do not return the rows they read

A `count(*)` returns one number, not the rows it counted. So the extra column holds a
**list** of those rows, made by a copy of the same `FROM` and `WHERE`:

```sql title="What PostgreSQL gets for SELECT count(*) FROM doctors WHERE on_call"
SELECT count(*),
       (SELECT COALESCE(json_agg(_isowatch_rows.r), '[]'::pg_catalog.json)
        FROM (SELECT json_build_array(doctors.xmin::text, doctors.id::text) AS r
              FROM doctors WHERE on_call LIMIT 10001) _isowatch_rows)::text AS __isowatch_0,
       pg_current_snapshot()::text AS __isowatch_1
FROM doctors WHERE on_call
```

The list is part of the same statement, so it holds exactly the rows the count saw. The
second extra column is the **snapshot**: it says which transactions were not finished
yet. [Counts and double bookings](phantoms.md) shows what it is for.

??? note "What is added to other kinds of statement"

    | Your statement | What IsoWatch adds |
    |---|---|
    | `UPDATE issue SET n = (SELECT count(*) FROM comment ...)` | the `old` and `new` columns, the list of rows the count read, and the snapshot |
    | `SELECT count(*) FROM a JOIN b ON ...` | two lists, one for each table, and the snapshot. See [A count over a join](phantoms.md#a-count-over-a-join) |
    | `SELECT owner, sum(balance) FROM accounts GROUP BY owner` | one list with every row the groups were built from, and the snapshot. Both come only in the first row of the result |
    | `SELECT EXISTS (SELECT 1 FROM booking WHERE ...)` | a list with at most one row, because `EXISTS` stops at the first, and the snapshot |
    | `INSERT ... SELECT ... WHERE NOT EXISTS (...)` | the `old` and `new` columns, a check of the condition on the new row, and the snapshot |
    | `INSERT` after a `SELECT` on the same table | the same check and snapshot, for the earlier `SELECT`. See [Check, then insert](phantoms.md#check-then-insert) |
    | `WITH s AS (INSERT INTO subscribers ... RETURNING id) INSERT INTO ...` | the `old` and `new` columns inside `s`, and a list of the rows `s` wrote |

## Your code does not see the extra columns

They are taken out before your code gets the result.

- **pgx**: `Scan`, `Values`, `FieldDescriptions`, `CollectRows` and the command tag are the same as
  without IsoWatch.
- **database/sql**: `Scan`, `Columns` and the number of changed rows are the same too.
- **The proxy**: your app gets the same reply, byte for byte.

## What is kept of a transaction

When a transaction commits, IsoWatch has a short record of it:

```text
Transaction B
  read  accounts(1) at version 760
  wrote accounts(1): replaced version 761, created version 762
```

| In the record | Example |
|---|---|
| Rows it read | table, key, version |
| Rows it wrote | table, key, old version, new version |
| The SQL, without its values | `SELECT balance FROM accounts WHERE id = $1` |
| Name, isolation level, start and commit time | `deposit`, `read committed` |
| The trace of the request, if there is one | `77c63e5e...` |
| The PostgreSQL cluster | its system identifier |

The values in your columns are never in it. Keys are stored as a short hash unless you
ask for the real ones. See [Privacy](../how-it-works.md#privacy).

Three rules keep the record true:

- **A transaction that rolls back leaves no record.** Nobody can have seen its writes.
- **After `ROLLBACK TO SAVEPOINT`, the writes made since the savepoint are forgotten.** The
  reads stay, because your code may still use what it read.
- **Reading a row you wrote yourself is not recorded.** It says nothing about other
  transactions.

## When a statement is left alone

IsoWatch adds columns only when it is sure that your statement still does the same thing.
If it is not sure, it sends your SQL exactly as you wrote it and does not follow that
statement. For example `SELECT DISTINCT`, `UNION` and window functions are left alone.

A statement that is left alone can hide a race. It adds nothing to an alert, because links come only from
statements that are followed.

- [Limitations](../limitations.md#statements-that-are-run-unchanged) lists every such statement.
- The [coverage report](../adopting.md#4-check-what-isowatch-can-see) shows which of your own
  statements are left alone, and why.

## Where to go next

<div class="iw-next" markdown>
[Lost updates <span>What the numbers prove</span>](lost-update.md)
[Counts and double bookings <span>When the row was not there yet</span>](phantoms.md)
[Limitations <span>What is left alone</span>](../limitations.md)
</div>
