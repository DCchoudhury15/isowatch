# GitHub Actions

A test calls your code 20 times at the same moment. If data is lost, the test fails, and GitHub shows a red check on the pull
request.

You need a Go test and a workflow file. Production can use an older PostgreSQL. Only the test database must be version 18.

## 1. Write the test

This example tests one function, `Deposit`:

```go title="bank.go"
package bank

import (
    "context"

    "github.com/jackc/pgx/v5"
    "github.com/jackc/pgx/v5/pgxpool"

    "github.com/DCchoudhury15/isowatch/capture"
)

type Bank struct {
    Pool *pgxpool.Pool
    Mon  *capture.Monitor
}

func (b *Bank) Deposit(ctx context.Context, id, amount int) error {
    return b.Mon.Do(ctx, b.Pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
        _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + $1 WHERE id = $2", amount, id)
        return err
    }, capture.WithName("deposit"))
}
```

```bash
go get github.com/DCchoudhury15/isowatch/isowatchtest@latest
```

```go title="bank_test.go"
package bank

import (
    "testing"

    "github.com/DCchoudhury15/isowatch/isowatchtest"
)

func TestDepositsAtOnce(t *testing.T) {
    pool := testPool(t)
    _, err := pool.Exec(t.Context(), `
        CREATE TABLE accounts (id int PRIMARY KEY, balance int NOT NULL);
        INSERT INTO accounts VALUES (1, 100)`)
    if err != nil {
        t.Fatal(err)
    }

    m := isowatchtest.New(t, pool, isowatchtest.Tables("accounts"))
    b := &Bank{Pool: pool, Mon: m.Monitor}
    isowatchtest.Concurrently(t, 20, func(int) error {
        return b.Deposit(t.Context(), 1, 50)
    }, isowatchtest.Repeat(5))
    m.ExpectNoAnomalies()
}
```

`Repeat(5)` runs the 20 calls five times. This finds bugs that happen only sometimes.

??? note "The helper testPool"

    It gives each test its own empty schema, so tests can run at the same time.

    ```go title="testdb_test.go"
    package bank

    import (
        "context"
        "fmt"
        "math/rand/v2"
        "os"
        "testing"

        "github.com/jackc/pgx/v5"
        "github.com/jackc/pgx/v5/pgxpool"
    )

    // testPool returns a pool on an empty schema that is dropped after the test.
    func testPool(t *testing.T) *pgxpool.Pool {
        t.Helper()
        dsn := os.Getenv("TEST_DATABASE_URL")
        if dsn == "" {
            if os.Getenv("CI") != "" {
                t.Fatal("TEST_DATABASE_URL is not set") // never skip in CI
            }
            t.Skip("TEST_DATABASE_URL is not set")
        }
        ctx := context.Background()
        admin, err := pgx.Connect(ctx, dsn)
        if err != nil {
            t.Fatal(err)
        }
        schema := fmt.Sprintf("test_%d", rand.Uint32())
        if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
            t.Fatal(err)
        }
        t.Cleanup(func() {
            _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
            _ = admin.Close(ctx)
        })

        cfg, err := pgxpool.ParseConfig(dsn)
        if err != nil {
            t.Fatal(err)
        }
        cfg.MaxConns = 20 // at least as many as calls at once
        cfg.ConnConfig.RuntimeParams["search_path"] = schema
        pool, err := pgxpool.NewWithConfig(ctx, cfg)
        if err != nil {
            t.Fatal(err)
        }
        t.Cleanup(pool.Close)
        return pool
    }
    ```

    - **`MaxConns = 20`** gives every call its own connection. With fewer, the calls wait for each other.
    - **`t.Fatal` when `CI` is set** makes sure that the test is never skipped on GitHub.

## 2. Run it on your laptop

```bash
docker run -d --name pg18 -p 55432:5432 -e POSTGRES_PASSWORD=postgres postgres:18
export TEST_DATABASE_URL=postgres://postgres:postgres@localhost:55432/postgres
go test -count=1 ./...
```

```text
ok      example.com/bank    0.120s
```

## 3. Add the workflow

```yaml title=".github/workflows/race-tests.yml"
name: race tests

on:
  pull_request:
  push:
    branches: [main]

permissions:
  contents: read

jobs:
  race-tests:
    runs-on: ubuntu-latest
    services:
      postgres:
        image: postgres:18
        env:
          POSTGRES_PASSWORD: postgres
        ports: ["5432:5432"]
        options: >-
          --health-cmd "pg_isready -U postgres"
          --health-interval 2s
          --health-timeout 3s
          --health-retries 30
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-go@v7
        with:
          go-version-file: go.mod
      - run: go test -count=1 ./...
        env:
          TEST_DATABASE_URL: postgres://postgres:postgres@localhost:5432/postgres
```

- The `--health` options make GitHub wait until PostgreSQL is ready.
- `-count=1` makes Go run the test every time, without its cache.

To block a merge when the test fails, open the settings of your repository. Make `race-tests` a required status check for `main`.

## 4. See it fail

Somebody adds a limit for the balance. Now the code reads the balance first:

```diff title="bank.go"
     return b.Mon.Do(ctx, b.Pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
-        _, err := tx.Exec(ctx, "UPDATE accounts SET balance = balance + $1 WHERE id = $2", amount, id)
+        var balance int
+        err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
+        if err != nil {
+            return err
+        }
+        if balance+amount > 1_000_000 {
+            return ErrLimit
+        }
+        _, err = tx.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
         return err
     }, capture.WithName("deposit"))
```

The code looks fine, and a test with one deposit passes. The race test fails:

```text
--- FAIL: TestDepositsAtOnce (0.08s)
    bank_test.go:23: IsoWatch saw 79 isolation anomalies (79 lost-update), and the test expects none.

        1) lost-update, 79 times, between transactions named "deposit"
           Lost update on test_640776311.accounts(1): a transaction wrote this row based on an old read
           and replaced 1 newer version(s) it never saw.
           ...
           Fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM accounts WHERE
           id = $1". ...

        IsoWatch counted 95 lost write(s): changes that were overwritten by a transaction that never saw them.
```

This output is shortened.

## 5. Fix it

The code needs the balance, so it must lock the row when it reads it:

```diff title="bank.go"
-        err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
+        err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1 FOR UPDATE", id).Scan(&balance)
```

Now the test passes. [Fix the bug](fix-a-race.md) shows other fixes.

## Good to know

- **The test checks only the code that it calls.** Write one test for each place that reads and then saves.
- **`go test -race` is something else.** It finds problems in Go memory, not in the database. You can use both.
- **On another CI system** you need the same three things: a `postgres:18` service, the variable with its address, and `go test`.

We ran the code on this page on a laptop with PostgreSQL 18.6. We checked the workflow file with `actionlint`, but did not run this
exact file on GitHub.
