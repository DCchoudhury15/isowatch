# Find races in tests and CI

!!! abstract "In short"

    The `isowatchtest` package makes `go test` fail when two calls of your code race and lose
    data. The message shows the SQL that raced and how to fix it. Only the **test** database
    has to be PostgreSQL 18.

## What a test does

```mermaid
flowchart TB
    N["New: watch the tables,<br/>open all connections"]:::iw
    W["Concurrently: 20 calls<br/>wait at a barrier"]:::pg
    A["Call 1"]:::a
    B["Call 2 ... 20"]:::b
    D[("PostgreSQL 18")]:::pg
    K["The test ends: did two<br/>calls contradict each other?"]:::iw
    F["Test fails,<br/>with the SQL and a fix"]:::bad
    O["Test passes"]:::ok
    N --> W
    W -->|same moment| A --> D
    W -->|same moment| B --> D
    D -->|row versions| K
    K -->|yes| F
    K -->|no| O
    classDef a fill:#2a2013,stroke:#f3bf73,stroke-width:1.5px,color:#f5f1f8
    classDef b fill:#12242c,stroke:#85cbe8,stroke-width:1.5px,color:#f5f1f8
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef bad fill:#2e1216,stroke:#ff6a62,stroke-width:1.5px,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

You do not check the balance yourself. The test finds the race, not the wrong number.

## What you need

- **PostgreSQL 18 for the tests.** Production can stay on an older version. The races in your
  code are the same.
- **Go 1.26 and a C compiler**, as for the [library](install.md#what-you-need).
- **Your code runs through the monitor**: with `m.Do`, `m.Begin`, or a pool wrapped with
  `m.Wrap(pool)`. What runs straight on the plain pool is not seen.

## Your first test

<div class="iw-steps" markdown>

1.  **Start a test database.**

    ```bash
    docker run -d --name pg18 -p 55432:5432 -e POSTGRES_PASSWORD=postgres postgres:18
    ```

2.  **Get the package.**

    ```bash
    go get github.com/DCchoudhury15/isowatch/isowatchtest@latest
    ```

3.  **Write the test.** `testPool` is your own helper. It connects to the test database and
    creates the tables.

    ```go title="deposit_test.go"
    import (
        "testing"

        "github.com/jackc/pgx/v5"

        "github.com/DCchoudhury15/isowatch/capture"
        "github.com/DCchoudhury15/isowatch/isowatchtest"
    )

    func TestDeposit(t *testing.T) {
        pool := testPool(t)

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

4.  **Run it.**

    ```bash
    ISOWATCH_TEST_DSN=postgres://postgres:postgres@localhost:55432/postgres go test ./...
    ```

</div>

If your code takes a `*capture.Monitor`, for example in a server struct, pass `m.Monitor`.

??? note "A testPool to copy"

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

    It drops the table, so use it only on a test database. When tests run at the same time,
    give each one its own schema: set `search_path` on the pool.
    [bank_test.go](../examples/bank/bank_test.go) shows how.

## What a failure looks like

The test above has a bug: it reads the balance, then writes it back. This is its real output:

```text
--- FAIL: TestDeposit (0.16s)
    deposit_test.go:42: IsoWatch saw 19 isolation anomalies (19 lost-update) that this test did not expect.
        Each one is a race that really happened in this test: PostgreSQL returned the row versions that prove it.

        1) lost-update, 19 times, between transactions named "deposit"
           Lost update on public.accounts(1): a transaction wrote this row based on an old read and
           replaced 1 newer version(s) it never saw.
           Rows: public.accounts(1)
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
           id = $1". Or write it as one relative update (for example SET balance = balance + $1) instead
           of reading and then writing. Or run these transactions at REPEATABLE READ or SERIALIZABLE and
           retry when PostgreSQL returns error 40001.
           18 more like this one (same kind, transaction names and SQL).

        IsoWatch counted 19 lost write(s): changes that were overwritten by a transaction that never saw them.

        IsoWatch checked 20 committed transaction(s) and tracked 40 statement(s).

        Next: apply the fix above and run the test again.
        If this test is meant to show the race, call m.ExpectAnomaly(isowatchtest.LostUpdate).
        If the race is acceptable, pass isowatchtest.IgnoreNames("deposit") or isowatchtest.IgnoreTables("accounts") to isowatchtest.New.
```

Read it in this order:

1. **What happened**: one deposit read version 1226344. Another one replaced it with 1226430.
   Then the first replaced 1226430, which it had never read.
2. **Fix**: what to change, with your own SQL in it.
3. **Lost writes**: 19 of the 20 deposits are gone.

A bug that happens many times is shown once, with a count. Each different bug gets its own
number. [Fix a race](recipes/fix-a-race.md) helps you choose a fix. With `FOR UPDATE` added to
the `SELECT`, this test passes.

## Make races happen

A race shows up only when the calls overlap. `Concurrently(t, n, fn)` starts `n` goroutines,
holds them until all are ready, and lets them go together. If a call returns an error or
panics, the test fails with that error.

- **Give the pool enough connections.** Set `MaxConns` to at least `n`. Otherwise calls wait for
  a connection and stop overlapping. `New` opens all connections at the start, for the same
  reason.
- **Repeat it,** if the race happens only sometimes:

    ```go
    isowatchtest.Concurrently(t, 20, fn, isowatchtest.Repeat(10))
    ```

- **Make the gap wider.** If a call is done before the next one starts, there is nothing to
  see. A short sleep between the read and the write, in a test build, makes the race reliable.

!!! tip "See it fail once"

    A test that never saw the race proves little. Run it against the buggy code first, and
    fix the code when the test fails.

## Say what you expect

| Call | What it does |
|---|---|
| `m.ExpectAnomaly(kind)` | the test is meant to show this race, for example `isowatchtest.LostUpdate`. It passes only if IsoWatch saw it. Other kinds still fail the test |
| `m.ExpectNoAnomalies()` | fails right away if there was any anomaly so far, even an expected one. Also fails if no transaction was checked at all, because then "no anomalies" proves nothing |
| `m.Anomalies()` | every anomaly so far, for your own checks |
| `m.LostWrites()` | how many writes were overwritten by a transaction that never saw them. In the bank example this is the money the database lost |
| `m.Stats()` | how many statements IsoWatch followed, and how many it could not |

The kinds are `LostUpdate`, `WriteSkew`, `GSingle`, `G2Item` and `G2`.
[The kinds](concepts/anomalies.md#the-kinds) explains them.

## Options for New

| Option | Use it when |
|---|---|
| `Tables("accounts", "billing.ledger")` | you want to watch only some tables. Without it, `New` watches every plain table with a primary key on the pool's `search_path` |
| `IgnoreTables(...)` | races on these tables are fine, for example a view counter |
| `IgnoreNames(...)` | transactions with these names (`capture.WithName`) may race |
| `GroupByTrace()` | you want to check whole requests. See below |
| `CheckerOptions(...)` | you need a [checker setting](reference/configuration.md#the-checker) that is not in this list |

!!! warning "Create your tables before you call New"

    `New` looks for the tables once. A table created later is not watched.

### Whole requests: GroupByTrace

By default each transaction is checked on its own. Some bugs need a whole request: it reads in
one transaction and writes in a later one, or it uses no transaction at all.
`GroupByTrace()` finds those.

```go
func TestDepositRequest(t *testing.T) {
    pool := testPool(t)
    m := isowatchtest.New(t, pool, isowatchtest.GroupByTrace())
    db := m.Wrap(pool)

    isowatchtest.Concurrently(t, 20, func(i int) error {
        ctx := isowatchtest.NewTrace(t.Context()) // one trace id per call

        var balance int
        err := db.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = 1").Scan(&balance)
        if err != nil {
            return err
        }
        _, err = db.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = 1", balance+1)
        return err
    })
}
```

It is off by default, for two reasons:

- **Every call needs its own trace id.** Wrap the context with `isowatchtest.NewTrace(ctx)`
  inside each call. Calls that share one trace count as one request, and the races between them
  are hidden.
- **It can report a race that lost nothing.** That is a request that reads a row and later
  changes it with `SET n = n + 1` in another transaction.

## Run it in CI

Add PostgreSQL 18 as a service. For GitHub Actions:

```yaml title=".github/workflows/test.yml"
jobs:
  test:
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
          go-version: "1.26"
      - run: go test -race -count=1 ./...
        env:
          ISOWATCH_TEST_DSN: postgres://postgres:postgres@localhost:5432/postgres
```

`-count=1` turns off Go's test cache, so the race is tried again on every run.
[Fail a pull request that adds a race](recipes/ci.md) shows the whole setup.

## A full example

[examples/bank/bank_test.go](../examples/bank/bank_test.go) tests the real deposit handlers of
the demo bank:

- `TestDepositLosesMoney` runs the buggy handler and expects the lost update. It also checks
  that IsoWatch counted exactly the money the database lost.
- `TestSafeDepositIsClean` runs the handler with `FOR UPDATE` and expects no anomalies.

## Where to go next

<div class="iw-next" markdown>
[Fail a pull request that adds a race <span>The CI setup, start to end</span>](recipes/ci.md)
[Fix the race you found <span>The five fixes, and when to use which</span>](recipes/fix-a-race.md)
[Watch the real app <span>The same check on live traffic</span>](adopting.md)
[The kinds of anomaly <span>What GSingle and G2Item mean</span>](concepts/anomalies.md#the-kinds)
</div>
