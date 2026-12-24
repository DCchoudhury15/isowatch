# Fix a race

!!! abstract "In short"

    You got an alert, and now you want to change the code. There are five fixes. Pick one with
    the diagram, change one or two statements, and prove it with a test. Every fix on this page
    was run on PostgreSQL 18 with 16 workers, and the results are shown.

## Pick the fix

Look at the statements in the alert. Then answer these questions about the code. Stop at the first yes:

```mermaid
flowchart TB
    Q1["Does it add a row that may exist only once?<br/><b>Yes: 3. Unique index</b>"]:::pg
    Q2["Does it save a count or sum of other rows?<br/><b>Yes: 4. Lock the parent row</b>"]:::pg
    Q3["Can SQL work out the new value?<br/><b>Yes: 1. One update</b>"]:::pg
    Q4["Can you lock the rows you read?<br/><b>Yes: 2. FOR UPDATE</b>"]:::pg
    F5["<b>5. SERIALIZABLE and a retry</b>"]:::ok
    Q1 -->|no| Q2
    Q2 -->|no| Q3
    Q3 -->|no| Q4
    Q4 -->|no| F5
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

| Fix | Typical case | Lost or wrong before | After |
|---|---|---|---|
| [1. One update](#1-write-it-as-one-update) | a balance, a counter, stock | 1,499 or 1,500 of 1,600 deposits | 0 |
| [2. FOR UPDATE](#2-lock-the-row-when-you-read-it) | a value your code must work out | 1,499 or 1,500 of 1,600 items | 0 |
| [3. Unique index](#3-let-an-index-refuse-the-second-row) | a booking, a user name, a coupon | 100 of 100 rooms booked twice or more | 0 |
| [4. Lock the parent row](#4-lock-the-parent-row-before-you-count) | a saved count or sum | 100 of 100 counts wrong | 0 |
| [5. SERIALIZABLE](#5-use-serializable-and-retry) | a rule over many rows | 99 or 100 of 100 shifts empty | 0 |

Each case ran 100 rounds. In each round 16 workers did the same thing at the same moment. The
"before" numbers are high because of that. In your app the race is rare, but it is the same race.

The code uses [pgx](https://github.com/jackc/pgx). `tx` is a normal transaction. The SQL is the
same in every language.

## 1. Write it as one update

Use this when SQL can work out the new value: add, subtract, set to a fixed value.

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

**What PostgreSQL does.** If another transaction is changing the row, the `UPDATE` waits. Then it
reads the row again, and adds to the **new** balance.

**With a condition.** To pay out only what is there, put the check into the `UPDATE` too. Then look
at how many rows it changed:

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

| 1,600 calls | Before | After |
|---|---|---|
| Deposit 1 each | <mark>balance 100 or 101</mark> | balance 1,600 |
| Take 1 each from an account with 100 | <mark>paid out 1,600</mark> | paid out 100, refused 1,500 |

This is the best fix when it fits. It is the shortest, it needs no retry, and it was as fast as the
code with the bug.

## 2. Lock the row when you read it

Use this when your code needs the value first: a list, a JSON document, a price rule.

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

**What PostgreSQL does.** The second `SELECT ... FOR UPDATE` waits until the first transaction has
ended. Then it returns the **newest** version of the row.

| 1,600 calls | Items kept |
|---|---|
| Before | <mark>100 or 101</mark> |
| After | 1,600 |
| Only half of the calls lock | <mark>147 to 173</mark> |

!!! warning "Every place that reads and then writes must lock"

    A plain `SELECT` does not wait for the lock. The last line of the table shows it: one place
    without `FOR UPDATE` is enough to lose data.

- **The read and the write must be in one transaction.** The lock ends with the transaction.
- **It costs waiting.** Calls on the same row now take turns. The 1,600 calls took about 1.4 seconds.
  Without the lock it was about 0.65 seconds. Calls on different rows do not wait for each other.
- **Two or more rows?** Lock them in the same order everywhere, for example
  `ORDER BY id FOR UPDATE`. A different order can end in a deadlock.
- **It cannot be used with a count.** See [fix 4](#4-lock-the-parent-row-before-you-count).

## 3. Let an index refuse the second row

Use this when the code checks that something does not exist, and then inserts it. `FOR UPDATE` does
not help here: there is no row to lock yet.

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

**What PostgreSQL does.** The second `INSERT` finds the same key in the index and waits for the
first transaction. If the first one commits, the second inserts nothing. If it rolls back, the
second gets the room.

| 16 people want each of 100 rooms | Before | After |
|---|---|---|
| Rooms booked more than once | <mark>100</mark> | 0 |
| "Yes" answers | 1,595 to 1,600 | 100 |

`CREATE UNIQUE INDEX` fails if the table already has double rows. Clean them up first. On a big live
table, use `CREATE UNIQUE INDEX CONCURRENTLY`.

??? note "Times that overlap"

    A unique index cannot say "these two time ranges overlap". An exclusion constraint can:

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

    As before, 0 changed rows means that the time is taken. In our run 1,600 calls asked for
    overlapping slots of 90 minutes. 100 were booked, and no two of them overlapped.

## 4. Lock the parent row before you count

Use this when you save a count or a sum of other rows. Here `issues.num_comments` holds the
number of comments.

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

**What PostgreSQL does.** At the default level, READ COMMITTED, each statement sees what was
committed before **that statement** started. The lock makes the second transaction wait. Its count
starts after the first one has committed, so it sees the first one's comment.

| 16 comments on each of 100 issues | Before | After |
|---|---|---|
| Issues with a wrong number | <mark>100</mark> | 0 |

The 1,600 calls took about 1.1 seconds. Without the lock it was about 0.85 seconds.

!!! danger "Lock first, then insert"

    If `comments.issue_id` is a foreign key, the `INSERT` already puts a small lock on the
    parent row. Two transactions that both insert, and then both ask for `FOR UPDATE`, wait for
    each other. In our run 15 of 16 calls failed with a deadlock (error 40P01), and one round took
    14 to 15 seconds.

If you only need the number, fix 1 is shorter: `SET num_comments = num_comments + 1`.
[Counts and double bookings](../concepts/phantoms.md#a-count-that-missed-a-row) explains why the count is
wrong without the lock.

## 5. Use SERIALIZABLE and retry

Use this when the rule covers many rows or tables, or when you cannot find every place that
writes. The code stays as it is. The transaction starts at a stricter level, and it must be ready to
run again:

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

**What PostgreSQL does.** It lets the transactions run at the same time and watches what they read.
If the result could not come from running them one after another, it rejects one with error 40001. A
rejected transaction has changed nothing. You run it again from the start.

The retry loop, complete:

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

It uses `math/rand/v2` and `github.com/jackc/pgx/v5/pgconn`. These parts matter:

- **The whole transaction runs again**, with new reads. A retry of only the last statement fails.
- **`COMMIT` can return 40001 too.** So the loop is around the commit, not inside the transaction.
- **40P01 is a deadlock.** It is safe to retry for the same reason.
- **The wait is random.** Otherwise the same transactions meet again.
- **No email, no payment, no call to another service inside.** The function can run many times.

| 16 doctors leave each of 100 shifts at once. One must stay | Shifts left empty |
|---|---|
| READ COMMITTED | <mark>99 or 100</mark> |
| REPEATABLE READ | <mark>100</mark> |
| SERIALIZABLE with the retry | 0 |

It is the most expensive fix when many calls meet. The 1,600 calls needed about 5,900 tries and 4
seconds. Without it they took 0.2 seconds. None gave up.

!!! warning "Every transaction in the rule must use SERIALIZABLE"

    We let two doctors leave at once, one at SERIALIZABLE and one at READ COMMITTED. All 100 shifts
    ended empty, the same as without any fix. With both at SERIALIZABLE, none did.

IsoWatch can do this fix for you while the app runs, only for the transactions that raced, with the
retry built in. See [Watch first, then protect](watch-then-protect.md).

## Prove the fix

A race that you do not see is not proof that it is gone. A test with
[isowatchtest](../testing.md) runs the code many times at once and fails if two calls raced.

<div class="iw-steps" markdown>

1.  **Write the test before you fix the code.** This is the whole test for the cart from fix 2:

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

    `addToCart` must accept the transaction of IsoWatch. Give it an interface with the methods it
    needs, here `QueryRow` and `Exec`. Then a `pgx.Tx` still works in the app.

2.  **See it fail.** This is the output with the old code, shortened:

    ```text
    --- FAIL: TestAddToCartKeepsEveryItem (0.04s)
        cart_test.go:41: IsoWatch saw 15 isolation anomalies (15 lost-update), and the test expects none.
            1) lost-update, 15 times, between transactions named "add-to-cart"
            ...
            IsoWatch counted 15 lost write(s): changes that were overwritten by a transaction that never saw them.
            IsoWatch checked 16 committed transaction(s) and tracked 32 statement(s).
    ```

3.  **Fix the code and run it again.**

    ```bash
    go test -count=20 -run TestAddToCart .
    ```

    With `FOR UPDATE` it passes, 20 times out of 20.

4.  **Watch the live app.** After the deploy, the count of this issue stops growing. See
    [Metrics and alerts](../alerts.md).

</div>

The test drops the table, so run it only on a test database.

## Where to go next

<div class="iw-next" markdown>
[Fail a pull request that adds a race <span>Run this test on every change</span>](ci.md)
[Watch first, then protect <span>Stop the losses while you fix the code</span>](watch-then-protect.md)
[GORM and sqlx <span>The same fixes, written for them</span>](gorm-sqlx.md)
[Write skew <span>Why REPEATABLE READ is not enough</span>](../concepts/write-skew.md)
</div>
