# Fail a pull request that adds a race

!!! abstract "In short"

    A test calls your code 20 times at the same moment, against a real PostgreSQL 18. If two calls
    race, `go test` fails, and GitHub shows a red check on the pull request. You need a test
    and a workflow file.

## What happens on a pull request

```mermaid
flowchart TB
    P["Pull request"]:::pg
    G["GitHub Actions<br/>starts postgres:18"]:::pg
    T["go test with isowatchtest:<br/>20 calls at once"]:::iw
    Q("Did two<br/>calls race?"):::iw
    R["Red check, with<br/>the SQL and a fix"]:::bad
    O["Green check"]:::ok
    P --> G --> T --> Q
    Q -->|yes| R
    Q -->|no| O
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef bad fill:#2e1216,stroke:#ff6a62,stroke-width:1.5px,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

Only the test database has to be PostgreSQL 18. Production can be older.

## The code under test

A small package with one deposit. The `Monitor` is part of it, so the test can put in its own:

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

Your app may already have its monitor in a struct like this. If it uses GORM or `database/sql`, see
[GORM and sqlx](gorm-sqlx.md).

## 1. Write the test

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

`Repeat(5)` runs the 20 calls five times. A race that happens only sometimes is then found much more
often.

The helper gives each test its own empty schema, so tests can run at the same time:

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

Two lines in it matter in CI:

- **`MaxConns = 20`**: with fewer connections than calls, the calls wait for each other and cannot
  race.
- **`t.Fatal` when `CI` is set**: GitHub sets the variable `CI`. Without this check, a missing database
  would skip the test, and the check would be green without testing anything.

Run it on your machine first:

```bash
docker run -d --name pg18 -p 55432:5432 -e POSTGRES_PASSWORD=postgres postgres:18
export TEST_DATABASE_URL=postgres://postgres:postgres@localhost:55432/postgres
go test -count=1 ./...
```

```text
ok      example.com/bank    0.120s
```

## 2. Add the workflow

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

- **The health options** make GitHub wait until PostgreSQL answers.
- **`-count=1`** turns off Go's test cache, so the race is tried again on every run.
- **A C compiler** is needed for the build. The `ubuntu-latest` machines have one.

To stop a merge when the test fails, open the settings of the repository and make the check
`race-tests` a required status check for `main`.

## 3. See it fail

A pull request adds a limit to the account. To check it, the code now reads the balance first.
The line that defines `ErrLimit` is left out here:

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

It looks right, and a normal test with one deposit passes. The race test does not:

```text
--- FAIL: TestDepositsAtOnce (0.08s)
    bank_test.go:23: IsoWatch saw 79 isolation anomalies (79 lost-update), and the test expects none.
        Each one is a race that really happened in this test: PostgreSQL returned the row versions that prove it.

        1) lost-update, 79 times, between transactions named "deposit"
           Lost update on test_640776311.accounts(1): a transaction wrote this row based on an old read
           and replaced 1 newer version(s) it never saw.
           Rows: test_640776311.accounts(1)
           What happened (one example):
             deposit (txn 3c675243)  read      test_640776311.accounts(1) version 1572159
               SELECT balance FROM accounts WHERE id = $1
             deposit (txn 582b98de)  replaced  test_640776311.accounts(1) version 1572159
               UPDATE accounts SET balance = $1 WHERE id = $2
             deposit (txn 582b98de)  wrote     test_640776311.accounts(1) version 1572160
               UPDATE accounts SET balance = $1 WHERE id = $2
             deposit (txn 3c675243)  replaced  test_640776311.accounts(1) version 1572160
               UPDATE accounts SET balance = $1 WHERE id = $2
           Fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM accounts WHERE
           id = $1". Or write it as one relative update (for example SET balance = balance + $1) instead
           of reading and then writing. Or run these transactions at REPEATABLE READ or SERIALIZABLE and
           retry when PostgreSQL returns error 40001.
           78 more like this one (same kind, transaction names and SQL).

        IsoWatch counted 95 lost write(s): changes that were overwritten by a transaction that never saw them.

        IsoWatch checked 100 committed transaction(s) and tracked 200 statement(s).

        Next: apply the fix above and run the test again.
        If this test is meant to show the race, call m.ExpectAnomaly(isowatchtest.LostUpdate).
        If the race is acceptable, pass isowatchtest.IgnoreNames("deposit") or isowatchtest.IgnoreTables("accounts") to isowatchtest.New.
FAIL
FAIL    example.com/bank    0.087s
FAIL
```

`go test` ends with exit code 1, so the check is red.

## 4. Fix it in the same pull request

The code needs the balance, so the row must be locked when it is read. That is
[fix 2](fix-a-race.md#2-lock-the-row-when-you-read-it):

```diff title="bank.go"
-        err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
+        err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1 FOR UPDATE", id).Scan(&balance)
```

```text
ok      example.com/bank    0.121s
```

## Good to know

- **The test finds races only in the code it calls.** Write one for each place that reads and then
  writes: a deposit, a booking, a counter.
- **A race is a matter of timing.** The code of the pull request above failed in all 11 runs we made. A race with a very short
  gap can need more rounds: raise `Repeat`.
- **`go test -race` is something else.** It finds two goroutines that use the same memory. It does not see
  the database. You can use both: `go test -race -count=1 ./...`.
- **Accept a race on purpose** with `isowatchtest.IgnoreNames` or `isowatchtest.IgnoreTables`. See
  [Options for New](../testing.md#options-for-new).
- **Another CI system** needs the same three things: a `postgres:18` service, the variable with its address, and
  `go test`.

??? note "How this page was tested"

    The package, the test, the failure and the fix were run on a laptop with PostgreSQL 18.6, with the
    commands shown. The workflow file was checked with `actionlint`. It uses the same service and the
    same versions of the actions as the workflow of
    [IsoWatch itself](../../.github/workflows/ci.yml). It was not run on GitHub as it stands here.

## Where to go next

<div class="iw-next" markdown>
[Find races in tests <span>Every option of isowatchtest</span>](../testing.md)
[Fix a race <span>The five fixes, with results</span>](fix-a-race.md)
[Watch the live app <span>For the races no test covers</span>](watch-then-protect.md)
</div>
