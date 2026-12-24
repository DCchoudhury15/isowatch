# GORM and sqlx

GORM and sqlx both use Go's `database/sql`. You wrap the database connection once, where your app opens it. Your queries
stay the same.

You need PostgreSQL 18, Go 1.26 and a C compiler.

## 1. Wrap the connection

=== "GORM"

    ```go
    cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
    if err != nil {
        log.Fatal(err)
    }
    connector := stdlib.GetConnector(*cfg)

    // A plain connection, only for the setup. Create your tables first.
    plain := sql.OpenDB(connector)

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

    // The connection for your app, with IsoWatch in it.
    db, err := gorm.Open(postgres.New(postgres.Config{
        Conn: sql.OpenDB(mon.WrapConnector(connector)),
    }), &gorm.Config{})
    ```

=== "sqlx"

    ```go
    connector, err := pq.NewConnector(os.Getenv("DATABASE_URL"))
    if err != nil {
        log.Fatal(err)
    }

    // A plain connection, only for the setup. Create your tables first.
    plain := sql.OpenDB(connector)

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

    // The connection for your app, with IsoWatch in it.
    db := sqlx.NewDb(sql.OpenDB(mon.WrapConnector(connector)), "postgres")
    ```

`report` is your function that gets each alert. This one prints it:

```go
func report(a checker.Anomaly) {
    fmt.Println(a.Kind+":", a.Summary)
    for _, s := range a.Steps {
        fmt.Println("   ", s)
    }
    fmt.Println("    fix:", a.Fix)
}
```

## 2. Give each kind of work a name

Add one line at the top of the function. The name appears in the alert:

```go
ctx = capture.WithNameContext(ctx, "deposit")
```

Then pass this `ctx` to the database:

- **GORM:** `db.WithContext(ctx)`
- **sqlx:** the methods that take a context, such as `BeginTxx`, `GetContext` and `NamedExecContext`

## 3. Read the alert

We ran 20 deposits of 50 at the same time, with this code:

=== "GORM"

    ```go
    return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
        var a Account
        if err := tx.First(&a, id).Error; err != nil {
            return err
        }
        a.Balance += amount
        return tx.Save(&a).Error
    })
    ```

    The balance should be 1000. IsoWatch printed one alert for each problem:

    ```text
    lost-update: Lost update on public.accounts(1):
        a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.
        deposit (txn 84e62d0f) read public.accounts(1) version 1507123:
            SELECT * FROM "accounts" WHERE "accounts"."id" = $1 ORDER BY "accounts"."id" LIMIT $2
        deposit (txn 24db55ef) replaced public.accounts(1) version 1507123:
            UPDATE "accounts" SET "balance"=$1 WHERE "id" = $2
        ...
    20 deposits of 50. The balance should be 1000. It is 200.
    IsoWatch counted lost writes: 16
    ```

=== "sqlx"

    ```go
    var a Account
    if err := tx.GetContext(ctx, &a, "SELECT id, balance FROM accounts WHERE id = $1", id); err != nil {
        return err
    }
    a.Balance += amount
    if _, err := tx.NamedExecContext(ctx, "UPDATE accounts SET balance = :balance WHERE id = :id", a); err != nil {
        return err
    }
    return tx.Commit()
    ```

    The balance should be 1000. IsoWatch printed one alert for each problem:

    ```text
    lost-update: Lost update on public.accounts(1):
        a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.
        deposit (txn 30730014) read public.accounts(1) version 1509020:
            SELECT id, balance FROM accounts WHERE id = $1
        deposit (txn da1934e4) replaced public.accounts(1) version 1509020:
            UPDATE accounts SET balance = $1 WHERE id = $2
        ...
    20 deposits of 50. The balance should be 1000. It is 100.
    IsoWatch counted lost writes: 18
    ```

??? note "A full program to try, with GORM"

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

??? note "A full program to try, with sqlx"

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

To run a full program: `go mod init example.com/shop`, then `go mod tidy`, then `go run .`. Set `DATABASE_URL` to an empty
test database, for example `postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable`.

## 4. Fix it

**Let SQL do the adding.** This is the best fix when it fits.

=== "GORM"

    ```go
    err := db.WithContext(ctx).Model(&Account{ID: id}).
        Update("balance", gorm.Expr("balance + ?", amount)).Error
    ```

=== "sqlx"

    ```go
    _, err := db.ExecContext(ctx,
        "UPDATE accounts SET balance = balance + $1 WHERE id = $2", amount, id)
    ```

**Or lock the row when you read it.**

=== "GORM"

    ```go
    // clause is gorm.io/gorm/clause
    err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&a, id).Error
    ```

=== "sqlx"

    ```go
    err := tx.GetContext(ctx, &a, "SELECT id, balance FROM accounts WHERE id = $1 FOR UPDATE", id)
    ```

We ran all four. The balance was 1000 every time, with no alert.

[Fix the bug](fix-a-race.md) shows the fixes for counts and bookings.

## Good to know

- **`tx.Save` in GORM writes every column.** So two requests that change different columns can overwrite each other. Use
  `Updates` with only the columns you changed.
- **If you read and save without a transaction,** IsoWatch must check whole requests. Set
  `checker.Options{GroupBy: checker.ByTrace}` and give each request a trace id.
  [Why](../adopting.md#one-request-two-statements)

??? note "Protection with GORM and sqlx"

    [Protection](../concepts/protection.md) makes PostgreSQL refuse a transaction that would lose data. Your code must then
    run again.

    - **GORM:** put a [retry loop](fix-a-race.md#5-use-serializable-and-retry) around `db.Transaction(...)`.
    - **sqlx:** use `mon.DoSQL`. It repeats the function for you:

    ```go
    err := mon.DoSQL(ctx, db.DB, nil, func(stx *sql.Tx) error {
        tx := &sqlx.Tx{Tx: stx, Mapper: db.Mapper}
        // read and write with tx as usual
        return nil
    })
    ```

Tested with GORM v1.31.2 (PostgreSQL driver v1.6.0, pgx v5.11.0), sqlx v1.4.0 and lib/pq v1.12.3, on PostgreSQL 18.6.
