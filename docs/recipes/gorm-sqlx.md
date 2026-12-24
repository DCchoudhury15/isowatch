# Add it to a GORM or sqlx app

!!! abstract "In short"

    GORM and sqlx both use Go's `database/sql`. You wrap the connection **once**, where the app
    opens the database. The queries stay as they are. This page does it with one small app, from
    the first run to a tested fix.

## Where IsoWatch goes

```mermaid
flowchart TB
    Y["Your code"]:::pg
    G["GORM or sqlx"]:::pg
    D["database/sql"]:::pg
    W["mon.WrapConnector"]:::iw
    C["pgx or lib/pq"]:::pg
    P[("PostgreSQL 18")]:::pg
    Y --> G --> D --> W --> C --> P
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

GORM and sqlx do not know that IsoWatch is there. They get a normal `*sql.DB`.

## What you need

- **PostgreSQL 18.** In a clone of the repo, `make db` starts one on port 55432.
- **Go 1.26 and a C compiler.** See [Install](../install.md#the-go-library).
- **A new folder** with `go mod init example.com/shop`.

```bash
export DATABASE_URL='postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable'
```

The programs make a table called `accounts`. Use an empty database.

## 1. The app before

It makes 20 deposits of 50 at the same time, on one account. Each deposit reads the account, adds
the amount in Go, and saves it.

=== "GORM"

    ```go title="main.go"
    package main

    import (
        "context"
        "fmt"
        "log"
        "os"
        "sync"

        "gorm.io/driver/postgres"
        "gorm.io/gorm"
    )

    type Account struct {
        ID      int64 `gorm:"primaryKey"`
        Balance int64
    }

    // deposit reads the account, changes it in Go, and saves it.
    func deposit(ctx context.Context, db *gorm.DB, id, amount int64) error {
        return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
            var a Account
            if err := tx.First(&a, id).Error; err != nil {
                return err
            }
            a.Balance += amount
            return tx.Save(&a).Error
        })
    }

    func main() {
        ctx := context.Background()
        db, err := gorm.Open(postgres.Open(os.Getenv("DATABASE_URL")), &gorm.Config{})
        if err != nil {
            log.Fatal(err)
        }
        if err := db.AutoMigrate(&Account{}); err != nil {
            log.Fatal(err)
        }
        db.Save(&Account{ID: 1, Balance: 0})

        var wg sync.WaitGroup
        for range 20 {
            wg.Go(func() {
                if err := deposit(ctx, db, 1, 50); err != nil {
                    log.Print(err)
                }
            })
        }
        wg.Wait()

        var a Account
        db.First(&a, 1)
        fmt.Printf("20 deposits of 50. The balance should be 1000. It is %d.\n", a.Balance)
    }
    ```

=== "sqlx"

    ```go title="main.go"
    package main

    import (
        "context"
        "fmt"
        "log"
        "os"
        "sync"

        "github.com/jmoiron/sqlx"
        _ "github.com/lib/pq"
    )

    type Account struct {
        ID      int64
        Balance int64
    }

    // deposit reads the account, changes it in Go, and writes it back.
    func deposit(ctx context.Context, db *sqlx.DB, id, amount int64) error {
        tx, err := db.BeginTxx(ctx, nil)
        if err != nil {
            return err
        }
        defer tx.Rollback()
        var a Account
        if err := tx.GetContext(ctx, &a, "SELECT id, balance FROM accounts WHERE id = $1", id); err != nil {
            return err
        }
        a.Balance += amount
        if _, err := tx.NamedExecContext(ctx, "UPDATE accounts SET balance = :balance WHERE id = :id", a); err != nil {
            return err
        }
        return tx.Commit()
    }

    func main() {
        ctx := context.Background()
        db, err := sqlx.Open("postgres", os.Getenv("DATABASE_URL"))
        if err != nil {
            log.Fatal(err)
        }
        db.MustExec(`CREATE TABLE IF NOT EXISTS accounts (id bigint PRIMARY KEY, balance bigint NOT NULL)`)
        db.MustExec(`INSERT INTO accounts VALUES (1, 0) ON CONFLICT (id) DO UPDATE SET balance = 0`)

        var wg sync.WaitGroup
        for range 20 {
            wg.Go(func() {
                if err := deposit(ctx, db, 1, 50); err != nil {
                    log.Print(err)
                }
            })
        }
        wg.Wait()

        var balance int64
        if err := db.Get(&balance, "SELECT balance FROM accounts WHERE id = 1"); err != nil {
            log.Fatal(err)
        }
        fmt.Printf("20 deposits of 50. The balance should be 1000. It is %d.\n", balance)
    }
    ```

```bash
go mod tidy
go run .
```

```text
20 deposits of 50. The balance should be 1000. It is 150.
```

No call returned an error. 850 is missing.

## 2. Wrap the connection

Three things change. The setup now runs on a plain connection, the app's connection goes through
`mon.WrapConnector`, and `deposit` gets a name.

=== "GORM"

    **In `main`,** in place of `gorm.Open(postgres.Open(...))`:

    ```go hl_lines="32"
    cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
    if err != nil {
        log.Fatal(err)
    }
    connector := stdlib.GetConnector(*cfg)

    // A plain connection for the setup. IsoWatch looks for the tables when
    // it starts, so create them first.
    plain := sql.OpenDB(connector)
    setup, err := gorm.Open(postgres.New(postgres.Config{Conn: plain}), &gorm.Config{})
    if err != nil {
        log.Fatal(err)
    }
    if err := setup.AutoMigrate(&Account{}); err != nil {
        log.Fatal(err)
    }

    sink := capture.NewCheckerSink(checker.Options{}, report)
    defer sink.Close()
    mon, err := capture.New(ctx, capture.SQLQuerier(plain), capture.Config{
        Tables:  []string{"accounts"},
        Sink:    sink,
        KeyMode: capture.RawKeys, // show the real id in alerts, not a hash
    })
    if err != nil {
        log.Fatal(err)
    }
    defer mon.Close()

    // The app's connection, with IsoWatch in between.
    db, err := gorm.Open(postgres.New(postgres.Config{
        Conn: sql.OpenDB(mon.WrapConnector(connector)),
    }), &gorm.Config{})
    ```

    **In `deposit`,** one new line at the top. GORM passes the context on, because the code already
    calls `db.WithContext(ctx)`:

    ```go
    ctx = capture.WithNameContext(ctx, "deposit")
    ```

=== "sqlx"

    **In `main`,** in place of `sqlx.Open(...)`:

    ```go hl_lines="26"
    connector, err := pq.NewConnector(os.Getenv("DATABASE_URL"))
    if err != nil {
        log.Fatal(err)
    }

    // A plain connection for the setup. IsoWatch looks for the tables when
    // it starts, so create them first.
    plain := sql.OpenDB(connector)
    setup := sqlx.NewDb(plain, "postgres")
    setup.MustExec(`CREATE TABLE IF NOT EXISTS accounts (id bigint PRIMARY KEY, balance bigint NOT NULL)`)
    setup.MustExec(`INSERT INTO accounts VALUES (1, 0) ON CONFLICT (id) DO UPDATE SET balance = 0`)

    sink := capture.NewCheckerSink(checker.Options{}, report)
    defer sink.Close()
    mon, err := capture.New(ctx, capture.SQLQuerier(plain), capture.Config{
        Tables:  []string{"accounts"},
        Sink:    sink,
        KeyMode: capture.RawKeys, // show the real id in alerts, not a hash
    })
    if err != nil {
        log.Fatal(err)
    }
    defer mon.Close()

    // The app's connection, with IsoWatch in between.
    db := sqlx.NewDb(sql.OpenDB(mon.WrapConnector(connector)), "postgres")
    ```

    The second argument, `"postgres"`, tells sqlx to write placeholders as `$1`.

    **In `deposit`,** one new line at the top. Use the methods that take the context, such as
    `BeginTxx`, `GetContext` and `NamedExecContext`:

    ```go
    ctx = capture.WithNameContext(ctx, "deposit")
    ```

Both use this small function to print an alert:

```go
func report(a checker.Anomaly) {
    fmt.Println(a.Kind+":", a.Summary)
    for _, s := range a.Steps {
        fmt.Println("   ", s)
    }
    fmt.Println("    fix:", a.Fix)
}
```

??? note "The whole program, with GORM"

    ```go title="main.go"
    package main

    import (
        "context"
        "database/sql"
        "fmt"
        "log"
        "os"
        "sync"

        "github.com/jackc/pgx/v5"
        "github.com/jackc/pgx/v5/stdlib"
        "gorm.io/driver/postgres"
        "gorm.io/gorm"

        "github.com/DCchoudhury15/isowatch/capture"
        "github.com/DCchoudhury15/isowatch/checker"
    )

    type Account struct {
        ID      int64 `gorm:"primaryKey"`
        Balance int64
    }

    // deposit reads the account, changes it in Go, and saves it.
    func deposit(ctx context.Context, db *gorm.DB, id, amount int64) error {
        ctx = capture.WithNameContext(ctx, "deposit")
        return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
            var a Account
            if err := tx.First(&a, id).Error; err != nil {
                return err
            }
            a.Balance += amount
            return tx.Save(&a).Error
        })
    }

    func report(a checker.Anomaly) {
        fmt.Println(a.Kind+":", a.Summary)
        for _, s := range a.Steps {
            fmt.Println("   ", s)
        }
        fmt.Println("    fix:", a.Fix)
    }

    func main() {
        ctx := context.Background()

        cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
        if err != nil {
            log.Fatal(err)
        }
        connector := stdlib.GetConnector(*cfg)

        // A plain connection for the setup. IsoWatch looks for the tables when
        // it starts, so create them first.
        plain := sql.OpenDB(connector)
        setup, err := gorm.Open(postgres.New(postgres.Config{Conn: plain}), &gorm.Config{})
        if err != nil {
            log.Fatal(err)
        }
        if err := setup.AutoMigrate(&Account{}); err != nil {
            log.Fatal(err)
        }

        sink := capture.NewCheckerSink(checker.Options{}, report)
        defer sink.Close()
        mon, err := capture.New(ctx, capture.SQLQuerier(plain), capture.Config{
            Tables:  []string{"accounts"},
            Sink:    sink,
            KeyMode: capture.RawKeys, // show the real id in alerts, not a hash
        })
        if err != nil {
            log.Fatal(err)
        }
        defer mon.Close()

        // The app's connection, with IsoWatch in between.
        db, err := gorm.Open(postgres.New(postgres.Config{
            Conn: sql.OpenDB(mon.WrapConnector(connector)),
        }), &gorm.Config{})
        if err != nil {
            log.Fatal(err)
        }
        db.Save(&Account{ID: 1, Balance: 0})

        var wg sync.WaitGroup
        for range 20 {
            wg.Go(func() {
                if err := deposit(ctx, db, 1, 50); err != nil {
                    log.Print(err)
                }
            })
        }
        wg.Wait()

        var a Account
        db.First(&a, 1)
        fmt.Printf("20 deposits of 50. The balance should be 1000. It is %d.\n", a.Balance)
        fmt.Println("IsoWatch counted lost writes:", sink.Checker().LostWrites())
        fmt.Print(mon.CoverageReport())
    }
    ```

??? note "The whole program, with sqlx"

    ```go title="main.go"
    package main

    import (
        "context"
        "database/sql"
        "fmt"
        "log"
        "os"
        "sync"

        "github.com/jmoiron/sqlx"
        "github.com/lib/pq"

        "github.com/DCchoudhury15/isowatch/capture"
        "github.com/DCchoudhury15/isowatch/checker"
    )

    type Account struct {
        ID      int64
        Balance int64
    }

    // deposit reads the account, changes it in Go, and writes it back.
    func deposit(ctx context.Context, db *sqlx.DB, id, amount int64) error {
        ctx = capture.WithNameContext(ctx, "deposit")
        tx, err := db.BeginTxx(ctx, nil)
        if err != nil {
            return err
        }
        defer tx.Rollback()
        var a Account
        if err := tx.GetContext(ctx, &a, "SELECT id, balance FROM accounts WHERE id = $1", id); err != nil {
            return err
        }
        a.Balance += amount
        if _, err := tx.NamedExecContext(ctx, "UPDATE accounts SET balance = :balance WHERE id = :id", a); err != nil {
            return err
        }
        return tx.Commit()
    }

    func report(a checker.Anomaly) {
        fmt.Println(a.Kind+":", a.Summary)
        for _, s := range a.Steps {
            fmt.Println("   ", s)
        }
        fmt.Println("    fix:", a.Fix)
    }

    func main() {
        ctx := context.Background()

        connector, err := pq.NewConnector(os.Getenv("DATABASE_URL"))
        if err != nil {
            log.Fatal(err)
        }

        // A plain connection for the setup. IsoWatch looks for the tables when
        // it starts, so create them first.
        plain := sql.OpenDB(connector)
        setup := sqlx.NewDb(plain, "postgres")
        setup.MustExec(`CREATE TABLE IF NOT EXISTS accounts (id bigint PRIMARY KEY, balance bigint NOT NULL)`)
        setup.MustExec(`INSERT INTO accounts VALUES (1, 0) ON CONFLICT (id) DO UPDATE SET balance = 0`)

        sink := capture.NewCheckerSink(checker.Options{}, report)
        defer sink.Close()
        mon, err := capture.New(ctx, capture.SQLQuerier(plain), capture.Config{
            Tables:  []string{"accounts"},
            Sink:    sink,
            KeyMode: capture.RawKeys, // show the real id in alerts, not a hash
        })
        if err != nil {
            log.Fatal(err)
        }
        defer mon.Close()

        // The app's connection, with IsoWatch in between.
        db := sqlx.NewDb(sql.OpenDB(mon.WrapConnector(connector)), "postgres")

        var wg sync.WaitGroup
        for range 20 {
            wg.Go(func() {
                if err := deposit(ctx, db, 1, 50); err != nil {
                    log.Print(err)
                }
            })
        }
        wg.Wait()

        var balance int64
        if err := db.Get(&balance, "SELECT balance FROM accounts WHERE id = 1"); err != nil {
            log.Fatal(err)
        }
        fmt.Printf("20 deposits of 50. The balance should be 1000. It is %d.\n", balance)
        fmt.Println("IsoWatch counted lost writes:", sink.Checker().LostWrites())
        fmt.Print(mon.CoverageReport())
    }
    ```

## 3. Run it and read the alert

```bash
go mod tidy
go run .
```

The first build takes about a minute, because it compiles PostgreSQL's SQL parser. This is the
real output, with one alert of many. Line breaks were added:

=== "GORM"

    ```text
    lost-update: Lost update on public.accounts(1):
        a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.
        deposit (txn 84e62d0f) read public.accounts(1) version 1507123:
            SELECT * FROM "accounts" WHERE "accounts"."id" = $1 ORDER BY "accounts"."id" LIMIT $2
        deposit (txn 24db55ef) replaced public.accounts(1) version 1507123:
            UPDATE "accounts" SET "balance"=$1 WHERE "id" = $2
        deposit (txn 24db55ef) wrote public.accounts(1) version 1507133:
            UPDATE "accounts" SET "balance"=$1 WHERE "id" = $2
        deposit (txn 84e62d0f) replaced public.accounts(1) version 1507133:
            UPDATE "accounts" SET "balance"=$1 WHERE "id" = $2
        fix: Lock the rows when you read them: add FOR UPDATE
            to "SELECT * FROM "accounts" WHERE "accounts"."id" = $1 ORDER BY "accounts"."id" LIMIT $2".
            Or write it as one relative update ...
    ...
    20 deposits of 50. The balance should be 1000. It is 200.
    IsoWatch counted lost writes: 16
    isowatch: tracked 100% of statements on watched tables (43 of 43)
    ```

    The `SELECT *` comes from `tx.First`, and the `UPDATE` comes from `tx.Save`.

=== "sqlx"

    ```text
    lost-update: Lost update on public.accounts(1):
        a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.
        deposit (txn 30730014) read public.accounts(1) version 1509020:
            SELECT id, balance FROM accounts WHERE id = $1
        deposit (txn da1934e4) replaced public.accounts(1) version 1509020:
            UPDATE accounts SET balance = $1 WHERE id = $2
        deposit (txn da1934e4) wrote public.accounts(1) version 1509041:
            UPDATE accounts SET balance = $1 WHERE id = $2
        deposit (txn 30730014) replaced public.accounts(1) version 1509041:
            UPDATE accounts SET balance = $1 WHERE id = $2
        fix: Lock the rows when you read them: add FOR UPDATE
            to "SELECT id, balance FROM accounts WHERE id = $1".
            Or write it as one relative update ...
    ...
    20 deposits of 50. The balance should be 1000. It is 100.
    IsoWatch counted lost writes: 18
    isowatch: tracked 100% of statements on watched tables (41 of 41)
    ```

- **The bug is still there.** IsoWatch only watches here.
- **The numbers agree.** With GORM, 200 is 4 deposits of 50, so 16 are lost. IsoWatch counted 16.
- **100% tracked** means that IsoWatch followed every statement on `accounts`. If yours is lower, see
  [Check what IsoWatch can see](../adopting.md#4-check-what-isowatch-can-see).

## 4. Fix it

=== "GORM"

    **Add in SQL.** The best fix when it fits:

    ```go
    err := db.WithContext(ctx).Model(&Account{ID: id}).
        Update("balance", gorm.Expr("balance + ?", amount)).Error
    ```

    **Or lock the row when you read it.** `clause` is `gorm.io/gorm/clause`:

    ```go
    err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&a, id).Error
    ```

=== "sqlx"

    **Add in SQL.** The best fix when it fits:

    ```go
    _, err := db.ExecContext(ctx,
        "UPDATE accounts SET balance = balance + $1 WHERE id = $2", amount, id)
    ```

    **Or lock the row when you read it:**

    ```go
    err := tx.GetContext(ctx, &a, "SELECT id, balance FROM accounts WHERE id = $1 FOR UPDATE", id)
    ```

We ran each of the four. Every time the balance was 1000, with no alert and no lost write.
[Fix a race](fix-a-race.md) helps you choose, and shows the fixes for counts and bookings.

## Good to know

- **Create the tables before `capture.New`.** It looks for them once, at the start.
- **`tx.Save` writes every column.** So two requests that change **different** columns of one row
  can also overwrite each other. `Updates` with only the changed columns avoids that.
- **Code without a transaction** is a read and a write on their own. By default IsoWatch checks each one
  alone and finds nothing: in our run the balance was 200 and there was no alert. Use
  `checker.Options{GroupBy: checker.ByTrace}` and give each request a trace id. Then the same race
  gave 19 alerts. See [One request, two statements](../adopting.md#one-request-two-statements).

??? note "Protection with GORM and sqlx"

    `mon.Protect("deposit")` works with both: the transaction then starts at SERIALIZABLE. But
    `database/sql` cannot run your code again when PostgreSQL rejects it. You have two ways:

    - **GORM:** put the [retry loop](fix-a-race.md#5-use-serializable-and-retry) around
      `db.Transaction(...)`. With pgx's driver, the error is a `*pgconn.PgError`.
    - **sqlx:** use `mon.DoSQL`. It gives you a `*sql.Tx`, and one line makes it a `*sqlx.Tx`:

    ```go
    err := mon.DoSQL(ctx, db.DB, nil, func(stx *sql.Tx) error {
        tx := &sqlx.Tx{Tx: stx, Mapper: db.Mapper}
        // read and write with tx as usual
        return nil
    })
    ```

    Both kept all 20 deposits in our run. For `sqlx`, `DoSQL` retried 59 times.

Tested with GORM v1.31.2 (its PostgreSQL driver v1.6.0, on pgx v5.11.0), sqlx v1.4.0 and
lib/pq v1.12.3, on PostgreSQL 18.6.

## Where to go next

<div class="iw-next" markdown>
[Fix a race <span>Choose the right fix, and prove it</span>](fix-a-race.md)
[Add IsoWatch to a Go app <span>Every option, and pgx without database/sql</span>](../adopting.md)
[Watch first, then protect <span>Take it to production</span>](watch-then-protect.md)
[Find races in tests <span>With go test</span>](../testing.md)
</div>
