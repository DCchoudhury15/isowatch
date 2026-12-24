# Fix the bug

You got an alert. Now you change the code. There are five fixes, and most need only one or two changed lines.

## Which fix do I need?

Look at the SQL in the alert. Take the first line that fits your code:

| What your code does | Fix |
|---|---|
| It adds a row that may exist only once: a booking, a user name, a coupon | [3. Unique index](#3-add-a-unique-index) |
| It saves a count or a sum of other rows | [4. Lock the parent row](#4-lock-the-parent-row-first) |
| It changes a number, and SQL can do the math | [1. One update](#1-use-one-update) |
| It needs the value in your code first | [2. Lock the row](#2-lock-the-row-when-you-read-it) |
| None of these. The rule covers many rows or tables | [5. SERIALIZABLE](#5-use-serializable-and-retry) |

The examples use Go with [pgx](https://github.com/jackc/pgx). `tx` is a normal transaction. The SQL is the same in every
language.

We tested each fix on PostgreSQL 18, with 16 requests at the same moment, 100 times.

## 1. Use one update

Let SQL do the math. This is the best fix when it fits: it is short, fast and needs no retry.

=== "Before"

    ```go
    var balance int
    err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
    if err != nil {
        return err
    }
    _, err = tx.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
    return err
    ```

=== "After"

    ```go
    _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + $1 WHERE id = $2", amount, id)
    return err
    ```

**Why it works:** the second `UPDATE` waits for the first one. Then it adds to the **new** balance.

**If you must check the balance first,** put the check into the `UPDATE`. Then look at how many rows changed:

```go
tag, err := tx.Exec(ctx,
    "UPDATE accounts SET balance = balance - $1 WHERE id = $2 AND balance >= $1", amount, id)
if err != nil {
    return err
}
if tag.RowsAffected() == 0 {
    return ErrNotEnough
}
```

**Result:** of 1,600 deposits, 1,499 or 1,500 were lost before. After the fix, none.

## 2. Lock the row when you read it

Add `FOR UPDATE` to the `SELECT`. Use this when your code needs the value first.

=== "Before"

    ```go
    var items []string
    err := tx.QueryRow(ctx, "SELECT items FROM carts WHERE id = $1", cart).Scan(&items)
    if err != nil {
        return err
    }
    items = append(items, item) // your rules, in Go
    _, err = tx.Exec(ctx, "UPDATE carts SET items = $1 WHERE id = $2", items, cart)
    return err
    ```

=== "After"

    ```go
    var items []string
    err := tx.QueryRow(ctx, "SELECT items FROM carts WHERE id = $1 FOR UPDATE", cart).Scan(&items)
    if err != nil {
        return err
    }
    items = append(items, item) // your rules, in Go
    _, err = tx.Exec(ctx, "UPDATE carts SET items = $1 WHERE id = $2", items, cart)
    return err
    ```

**Why it works:** the second request waits at its `SELECT` until the first one is done. Then it reads the newest value.

**Watch out for these:**

- **Every place that reads and then saves must lock.** If one place forgets it, data is still lost.
- The read and the save must be in the same transaction.
- If you lock several rows, always lock them in the same order, for example with `ORDER BY id FOR UPDATE`. Otherwise two
  requests can block each other (a deadlock).
- PostgreSQL refuses it on a `count(*)`. Lock the rows in a statement of their own first (`SELECT 1 FROM ... WHERE ... FOR UPDATE`),
  then count. If **new** rows can change the count, use [fix 4](#4-lock-the-parent-row-first).

**Result:** of 1,600 items, only 100 or 101 were kept before. After the fix, all 1,600. Requests for the same row now wait for
each other: 1.4 seconds in total instead of 0.65.

## 3. Add a unique index

Use this when your code checks that something does not exist, and then adds it.

=== "Before"

    ```go
    var n int
    err := tx.QueryRow(ctx,
        "SELECT count(*) FROM bookings WHERE room = $1 AND day = $2", room, day).Scan(&n)
    if err != nil {
        return err
    }
    if n > 0 {
        return ErrTaken
    }
    _, err = tx.Exec(ctx,
        "INSERT INTO bookings (room, day, who) VALUES ($1, $2, $3)", room, day, who)
    return err
    ```

=== "After"

    ```sql
    CREATE UNIQUE INDEX bookings_room_day ON bookings (room, day);
    ```

    ```go
    tag, err := tx.Exec(ctx, `
        INSERT INTO bookings (room, day, who) VALUES ($1, $2, $3)
        ON CONFLICT (room, day) DO NOTHING`, room, day, who)
    if err != nil {
        return err
    }
    if tag.RowsAffected() == 0 {
        return ErrTaken
    }
    return nil
    ```

**Why it works:** PostgreSQL itself refuses the second row.

**Before you add the index,** remove rows that are already double, or the command fails. On a large live table, use
`CREATE UNIQUE INDEX CONCURRENTLY`.

**Result:** 16 people wanted each of 100 rooms. Before, all 100 rooms were booked more than once. After the fix, none.

??? note "Bookings with a start and an end time"

    A unique index cannot check if two time ranges overlap. An exclusion constraint can:

    ```sql
    CREATE EXTENSION IF NOT EXISTS btree_gist;

    ALTER TABLE slots ADD CONSTRAINT slots_no_overlap
        EXCLUDE USING gist (room WITH =, during WITH &&);
    ```

    ```sql
    INSERT INTO slots (room, during, who)
    VALUES ($1, tstzrange($2, $3), $4)
    ON CONFLICT DO NOTHING;
    ```

    If no row was added, the time is taken.

## 4. Lock the parent row first

Use this when you save a count or a sum of other rows. Here, each issue stores its number of comments.

=== "Before"

    ```go
    _, err := tx.Exec(ctx, "INSERT INTO comments (issue_id, body) VALUES ($1, $2)", issue, body)
    if err != nil {
        return err
    }
    _, err = tx.Exec(ctx, `
        UPDATE issues SET num_comments = (SELECT count(*) FROM comments WHERE issue_id = $1)
        WHERE id = $1`, issue)
    return err
    ```

=== "After"

    ```go
    // First of all, so that the others wait here.
    _, err := tx.Exec(ctx, "SELECT id FROM issues WHERE id = $1 FOR UPDATE", issue)
    if err != nil {
        return err
    }
    _, err = tx.Exec(ctx, "INSERT INTO comments (issue_id, body) VALUES ($1, $2)", issue, body)
    if err != nil {
        return err
    }
    _, err = tx.Exec(ctx, `
        UPDATE issues SET num_comments = (SELECT count(*) FROM comments WHERE issue_id = $1)
        WHERE id = $1`, issue)
    return err
    ```

**Why it works:** the second request waits at the lock. When it counts, the comment of the first request is already there.

!!! warning "Lock before you insert"

    If you insert first and lock after, the two requests can block each other. In our test, 15 of 16 requests then failed with a
    deadlock (error 40P01).

**Result:** before, all 100 counts were wrong. After the fix, none.

If you only add one, this is shorter: `SET num_comments = num_comments + 1`.

## 5. Use SERIALIZABLE and retry

Use this when the rule covers many rows or tables. Your SQL stays the same. You start the transaction at PostgreSQL's strictest
level. PostgreSQL then refuses a transaction that would break something, and your code runs it again.

```go
func leave(ctx context.Context, pool *pgxpool.Pool, shift int, name string) error {
    return retry(ctx, func() error {
        opts := pgx.TxOptions{IsoLevel: pgx.Serializable}
        return pgx.BeginTxFunc(ctx, pool, opts, func(tx pgx.Tx) error {
            var onCall int
            err := tx.QueryRow(ctx,
                "SELECT count(*) FROM doctors WHERE shift = $1 AND on_call", shift).Scan(&onCall)
            if err != nil {
                return err
            }
            if onCall < 2 {
                return errLast
            }
            _, err = tx.Exec(ctx,
                "UPDATE doctors SET on_call = false WHERE shift = $1 AND name = $2", shift, name)
            return err
        })
    })
}
```

The retry function:

```go title="retry.go"
// retry calls run again when PostgreSQL asks for it. run must do one whole
// transaction, from BEGIN to COMMIT.
func retry(ctx context.Context, run func() error) error {
    const attempts = 20
    for i := 1; ; i++ {
        err := run()
        var pgErr *pgconn.PgError
        if !errors.As(err, &pgErr) || (pgErr.Code != "40001" && pgErr.Code != "40P01") {
            return err // it worked, or it failed for another reason
        }
        if i == attempts {
            return err
        }
        // Wait a little longer each time, and never the same time as the others.
        wait := rand.N(time.Millisecond << min(i, 6))
        select {
        case <-ctx.Done():
            return ctx.Err()
        case <-time.After(wait):
        }
    }
}
```

It uses `math/rand/v2` and `github.com/jackc/pgx/v5/pgconn`.

**Watch out for these:**

- **Every transaction in the rule must use SERIALIZABLE.** If only one of two uses it, nothing is protected.
- **Repeat the whole transaction,** with new reads, not only the last statement.
- **Do not send emails, take payments or call other services inside.** The function can run many times.

**Result:** before, 99 or 100 of 100 shifts had no doctor. After the fix, none. It is also the slowest fix when many requests meet: 4
seconds in total instead of 0.2.

IsoWatch can do this for you while the app runs. See [Protect it until you fix it](../concepts/protection.md).

## Check that it is fixed

Write a [test](../testing.md) that runs your code many times at once.

1. Run the test with the old code. It must fail.
2. Fix the code.
3. Run the test 20 times: `go test -count=20 -run TestAddToCart .`

After you deploy, the number of [lost writes](../alerts.md) should stop growing.

??? note "A full test for the cart from fix 2"

    ```go title="cart_test.go"
    package shop

    import (
        "fmt"
        "os"
        "testing"

        "github.com/jackc/pgx/v5"
        "github.com/jackc/pgx/v5/pgxpool"

        "github.com/DCchoudhury15/isowatch/capture"
        "github.com/DCchoudhury15/isowatch/isowatchtest"
    )

    func TestAddToCartKeepsEveryItem(t *testing.T) {
        ctx := t.Context()
        cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DSN")) // PostgreSQL 18
        if err != nil {
            t.Fatal(err)
        }
        cfg.MaxConns = 16 // as many connections as calls, so they overlap
        pool, err := pgxpool.NewWithConfig(ctx, cfg)
        if err != nil {
            t.Fatal(err)
        }
        t.Cleanup(pool.Close)
        _, err = pool.Exec(ctx, `
            DROP TABLE IF EXISTS carts;
            CREATE TABLE carts (id int PRIMARY KEY, items text[] NOT NULL DEFAULT '{}');
            INSERT INTO carts (id) VALUES (1)`)
        if err != nil {
            t.Fatal(err)
        }

        m := isowatchtest.New(t, pool, isowatchtest.Tables("carts"))
        isowatchtest.Concurrently(t, 16, func(i int) error {
            return m.Do(ctx, pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
                return addToCart(ctx, tx, 1, fmt.Sprint("item ", i))
            }, capture.WithName("add-to-cart"))
        })
        m.ExpectNoAnomalies()
    }
    ```

    The test deletes the table `carts`. Use it only on a test database.

    `addToCart` must accept a `*capture.Tx`. Give it an interface with `QueryRow` and `Exec`. Then it works with a `pgx.Tx` too.
