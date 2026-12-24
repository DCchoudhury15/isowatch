# What it adds to your SQL

IsoWatch adds a few columns to your SQL, to ask PostgreSQL which version of a row you read or replaced. It removes these columns before your
code gets the result.

## Row versions

PostgreSQL does not change a row in place. Each `UPDATE` saves a new version of the row.

Every version has a hidden column called `xmin`. It holds the number of the transaction that saved it. You can look at it:

```sql
SELECT xmin, id, balance FROM accounts WHERE id = 1;
--  xmin | id | balance
--   760 |  1 |     100
```

In these pages, "version 760" means `xmin` is 760.

## The extra columns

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

    This gives the version that you read, and the key of the row.

=== "UPDATE"

    ```sql title="Your SQL"
    UPDATE accounts SET balance = $1 WHERE id = $2
    ```

    ```sql title="What PostgreSQL gets"
    UPDATE accounts SET balance = $1 WHERE id = $2
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    ```

    `old` is the version you replaced. `new` is the version you saved.

    `RETURNING old.xmin` is new in PostgreSQL 18. This is why IsoWatch needs it.

=== "INSERT"

    ```sql title="Your SQL"
    INSERT INTO accounts (id, balance) VALUES ($1, $2)
    ```

    ```sql title="What PostgreSQL gets"
    INSERT INTO accounts (id, balance) VALUES ($1, $2)
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    ```

    There is no old row, so the `old` columns are empty.

=== "DELETE"

    ```sql title="Your SQL"
    DELETE FROM accounts WHERE id = $1
    ```

    ```sql title="What PostgreSQL gets"
    DELETE FROM accounts WHERE id = $1
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3
    ```

    There is no new row, so the `new` columns are empty.

If your SQL already has a `RETURNING`, the extra columns come after yours.

### Counts { #statements-that-do-not-return-the-rows-they-read }

A `count(*)` returns one number, not the rows. So IsoWatch adds one column with a list of the rows that were counted:

```sql title="What PostgreSQL gets for SELECT count(*) FROM doctors WHERE on_call"
SELECT count(*),
       (SELECT COALESCE(json_agg(_isowatch_rows.r), '[]'::pg_catalog.json)
        FROM (SELECT json_build_array(doctors.xmin::text, doctors.id::text) AS r
              FROM doctors WHERE on_call LIMIT 10001) _isowatch_rows)::text AS __isowatch_0,
       pg_current_snapshot()::text AS __isowatch_1
FROM doctors WHERE on_call
```

The last column is the snapshot. It says which transactions were not finished yet. IsoWatch needs it to find
[rows that you missed](phantoms.md#how-isowatch-sees-a-missing-row).

## Your code sees no difference

- **pgx and `database/sql`:** the columns, the values and the row count are the same as before.
- **The proxy:** your app gets the same answer, byte for byte.

## What IsoWatch keeps

When a transaction commits, IsoWatch keeps a short record:

```text
Transaction B
  read  accounts(1) at version 760
  wrote accounts(1): replaced version 761, created version 762
```

It also keeps the SQL without values, the name, the isolation level, the times, and the id of the request.

It never keeps the values in your columns. If a transaction is rolled back, there is no record.

## When it adds nothing

If IsoWatch is not sure that a change is safe, it sends your SQL exactly as you wrote it. See [Which SQL it can follow](../reference/sql.md).
