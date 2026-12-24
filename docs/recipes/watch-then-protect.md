# Go live step by step

Start IsoWatch in an app that already runs. At first it only watches, and your app behaves as before. You can stop after any step
and undo it.

You need IsoWatch in your app: the [Go library](../adopting.md) or the [proxy](../proxy.md). Step 4 works only with the Go library.

## 1. Only watch

IsoWatch only watches by default. Start with the tables where lost data would cost you most.

```go
sink := capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
    slog.Warn("race", "kind", a.Kind, "names", a.Names(), "summary", a.Summary, "fix", a.Fix)
})
mon, err := capture.New(ctx, pool, capture.Config{
    Tables:      []string{"accounts", "bookings"}, // start with the tables where a race costs you
    Sink:        sink,
    Logger:      slog.Default(),
    ReportEvery: 10 * time.Minute, // logs the coverage report
})
```

Give each kind of work a [name](../adopting.md#3-give-each-kind-of-work-a-name) now. You need it in step 4.

If your app runs on several servers, use the [collector](../collector.md) instead of `NewCheckerSink`.

**To undo:** use your normal pool again.

## 2. Check what it can see

Wait one day. Then look for this line in your log:

```text
isowatch: tracked 100% of statements on watched tables (1610 of 1610)
```

| What you see | What to do |
|---|---|
| 95% or more | go on |
| less, and an important statement is in the list | [try to write it in a simpler way](../adopting.md#4-check-what-isowatch-can-see) |
| `no statements on the 2 watched tables yet` | your code does not use the wrapped pool. Check step 1 |

If IsoWatch cannot see a statement, it cannot find a bug in it.

## 3. Fix the easy ones

Most lost updates need one changed line. [Fix the bug](fix-a-race.md) shows how.

If an alert is not a problem for you, [ignore it](../concepts/anomalies.md#ignore-what-you-accept).

## 4. Protect what you cannot fix today

[Protection](../concepts/protection.md) makes PostgreSQL refuse a transaction that would lose data. IsoWatch then runs it again.

**First, check your code.** The function that you give to `mon.Do` can run more than once. Move emails, payments and calls to other
services out of it.

**Then connect the shared list.** All your servers read the protected names from one small table:

```go
store, err := protection.NewPostgres(plainPool, "") // the table isowatch_protected
if err != nil {
    return err
}
mon, err := capture.New(ctx, pool, capture.Config{
    Tables:          []string{"accounts", "bookings"},
    Sink:            sink,
    Logger:          slog.Default(),
    ProtectionStore: store,
    MaxRetries:      100, // the default, 20, can be too low for one very busy row
})
```

Create the table once with `store.CreateTable(ctx)`, or with [this SQL](../production.md#the-table). While it is empty, nothing changes.

**Then add a name with SQL.** You do not need to deploy again:

```sql
INSERT INTO isowatch_protected (name, reason)
VALUES ('deposit', 'issue cf503ce7, protected by hand');
```

Within 5 seconds, all servers use it. If the alert shows two names, protect both.

**To undo:** delete the row.

```sql
DELETE FROM isowatch_protected WHERE name = 'deposit';
```

**What we measured:** 640 deposits on one row, from two copies of the app. Without protection, 600 were lost. With it, none.

## 5. Protect new problems by itself

When step 4 has worked for a while, IsoWatch can add the names itself.

=== "In the collector"

    Use this if your app runs on several servers:

    ```yaml title="config.yaml"
    processors:
      isowatch:
        protection:
          dsn: ${env:ISOWATCH_PROTECTION_DSN}
          duration: 24h
    ```

=== "In your app"

    ```go
    var mon *capture.Monitor
    sink := capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
        slog.Warn("race", "kind", a.Kind, "names", a.Names(), "summary", a.Summary)
        mon.ProtectFrom(a)
    })
    ```

    Set `ProtectFor: 24 * time.Hour` in `capture.Config`, so protection ends when the bug is fixed.

The first loss still happens. IsoWatch must see a problem before it can act.

**To undo:** remove this setting, and empty the table.

## What to watch

| Look at | Good | Not good |
|---|---|---|
| lost writes | the number stops growing | it still grows: another name in the alert is not protected |
| transactions checked | the number grows | it stands still: IsoWatch sees nothing |
| repeats (`mon.Stats().Retried`) | few | almost as many as transactions: fix the code |
| error 40001 in your app | none | raise `MaxRetries`, or use `mon.Do` |

The [collector](../collector.md) has the first two as [metrics](../alerts.md).

A protected name is a bug that is still in your code. Plan time to fix it.
