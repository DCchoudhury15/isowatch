# Go tests

With the package `isowatchtest`, `go test` fails when two calls of your code lose data. The message shows the
SQL and the fix.

Only the **test** database has to be PostgreSQL 18 or newer. Production can be older.

## 1. Start a test database

```bash
docker run -d --name pg18 -p 55432:5432 -e POSTGRES_PASSWORD=postgres postgres:18
```

## 2. Get the package

```bash
go get github.com/DCchoudhury15/isowatch/isowatchtest@latest
```

You need Go 1.26 and a C compiler.

## 3. Write the test

This test runs 20 deposits at the same moment:

```go title="deposit_test.go"
import (
    "testing"

    "github.com/jackc/pgx/v5"

    "github.com/DCchoudhury15/isowatch/capture"
    "github.com/DCchoudhury15/isowatch/isowatchtest"
)

func TestDeposit(t *testing.T) {
    pool := testPool(t) // your own helper, see below

    m := isowatchtest.New(t, pool, isowatchtest.Tables("accounts"))

    isowatchtest.Concurrently(t, 20, func(i int) error {
        return m.Do(t.Context(), pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
            var balance int
            err := tx.QueryRow(t.Context(),
                "SELECT balance FROM accounts WHERE id = 1").Scan(&balance)
            if err != nil {
                return err
            }
            _, err = tx.Exec(t.Context(),
                "UPDATE accounts SET balance = $1 WHERE id = 1", balance+1)
            return err
        }, capture.WithName("deposit"))
    })
}
```

Your code must run through `m`: use `m.Do`, `m.Begin` or `m.Wrap(pool)`. If your code needs a
`*capture.Monitor`, give it `m.Monitor`.

??? note "A testPool you can copy"

    ```go
    func testPool(t *testing.T) *pgxpool.Pool {
        t.Helper()
        ctx := context.Background()
        cfg, err := pgxpool.ParseConfig(os.Getenv("ISOWATCH_TEST_DSN"))
        if err != nil {
            t.Fatal(err)
        }
        cfg.MaxConns = 20 // at least as many as calls at once
        pool, err := pgxpool.NewWithConfig(ctx, cfg)
        if err != nil {
            t.Fatal(err)
        }
        t.Cleanup(pool.Close)
        _, err = pool.Exec(ctx, `
            DROP TABLE IF EXISTS accounts;
            CREATE TABLE accounts (id bigint PRIMARY KEY, balance bigint NOT NULL);
            INSERT INTO accounts VALUES (1, 100);`)
        if err != nil {
            t.Fatal(err)
        }
        return pool
    }
    ```

    It deletes the table `accounts`. Use it only on a test database. If your tests run at the same time, give each
    one its own schema, as in [bank_test.go](../examples/bank/bank_test.go).

## 4. Run it

```bash
ISOWATCH_TEST_DSN=postgres://postgres:postgres@localhost:55432/postgres go test ./...
```

The test above has a bug, so it fails:

```text
--- FAIL: TestDeposit (0.16s)
    deposit_test.go:42: IsoWatch saw 19 isolation anomalies (19 lost-update) that this test did not expect.

        1) lost-update, 19 times, between transactions named "deposit"
           What happened (one example):
             deposit (txn dfa8c6d1)  read      public.accounts(1) version 1226344
               SELECT balance FROM accounts WHERE id = $1
             deposit (txn 176e57a8)  replaced  public.accounts(1) version 1226344
               UPDATE accounts SET balance = $1 WHERE id = $2
             deposit (txn 176e57a8)  wrote     public.accounts(1) version 1226430
               UPDATE accounts SET balance = $1 WHERE id = $2
             deposit (txn dfa8c6d1)  replaced  public.accounts(1) version 1226430
               UPDATE accounts SET balance = $1 WHERE id = $2
           Fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM accounts WHERE
           id = $1". Or write it as one relative update ...

        IsoWatch counted 19 lost write(s): changes that were overwritten by a transaction that never saw them.
```

This output is shortened. 19 of the 20 deposits were lost. Add `FOR UPDATE` to the `SELECT`, and the test passes.

[Fix the bug](recipes/fix-a-race.md) shows all fixes. [GitHub Actions](recipes/ci.md) shows how to run this test on
every pull request.

## If the test does not find the bug

The calls must really run at the same time.

- **Use enough connections.** Set `MaxConns` to at least the number of calls.
- **Run it more often:** `isowatchtest.Concurrently(t, 20, fn, isowatchtest.Repeat(10))`.
- **Add a short sleep** between the read and the save, only in the test.

Always run the test once with the bug, and see it fail. A test that never failed proves little.

## Options

For `isowatchtest.New`:

| Option | What it does |
|---|---|
| `Tables("accounts", ...)` | watch only these tables. Without it, all tables with a primary key are watched |
| `IgnoreTables(...)` | problems on these tables are fine |
| `IgnoreNames(...)` | problems in transactions with these names are fine |
| `GroupByTrace()` | check whole requests. [See below](#whole-requests-groupbytrace) |

To check the result yourself:

| Call | What it does |
|---|---|
| `m.ExpectNoAnomalies()` | fails now if there was a problem, or if nothing was checked |
| `m.ExpectAnomaly(isowatchtest.LostUpdate)` | passes only if this problem happened |
| `m.LostWrites()` | how many writes were lost |
| `m.Anomalies()` | all problems so far |

### Code without a transaction { #whole-requests-groupbytrace }

If your code reads and saves without a transaction, use `GroupByTrace()` and give each call its own trace id:

```go
m := isowatchtest.New(t, pool, isowatchtest.GroupByTrace())
db := m.Wrap(pool)

isowatchtest.Concurrently(t, 20, func(i int) error {
    ctx := isowatchtest.NewTrace(t.Context()) // one for each call

    var balance int
    err := db.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = 1").Scan(&balance)
    if err != nil {
        return err
    }
    _, err = db.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = 1", balance+1)
    return err
})
```

If two calls share a trace id, IsoWatch sees them as one request and reports nothing.
