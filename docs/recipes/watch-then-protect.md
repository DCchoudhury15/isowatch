# Watch first, then protect

!!! abstract "In short"

    Start IsoWatch in an app that already runs, without changing how the app behaves. Look at what
    it finds, fix what is easy, and protect the rest. Each step can be undone on its own. Protection is
    off until step 4.

## The five steps

```mermaid
flowchart TB
    W["1. Only watch"]:::iw
    C["2. Can IsoWatch see<br/>your statements?"]:::iw
    Q("A race is reported.<br/>Easy to fix?"):::pg
    F["3. Fix the code"]:::ok
    P["4. Protect<br/>that name"]:::ok
    A["5. Protect every<br/>name that races"]:::ok
    W --> C --> Q
    Q -->|yes| F
    Q -->|not today| P
    P -.->|"later, fix it too"| F
    P -->|"worked well for a while"| A
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

You need an app with IsoWatch in it: [a Go app](../adopting.md), or the [proxy](../proxy.md) for
other languages. Steps 1 to 3 work with both. Steps 4 and 5 need the Go library, because the proxy
does not protect.

## 1. Only watch

Watching is the default. As long as nobody calls `Protect` or `ProtectFrom`, and no protection table
is set, every transaction runs at the level your code asks for.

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

Give each kind of transaction a name now, with `capture.WithName` or
[once per route](../adopting.md#3-name-what-runs). Without a name you cannot protect it later.

With more than one replica, use the [collector](../collector.md) in place of `NewCheckerSink`. A
checker inside one replica sees only the transactions of that replica.

**Undo:** use the plain pool again.

## 2. Check what it can see

Let it run for a day of normal traffic. Then read the coverage report in your logs. This one is from the
run described below:

```text
isowatch: tracked 100% of statements on watched tables (1610 of 1610)
```

| What you see | What to do |
|---|---|
| 95% or more | go on |
| Less, and the list shows a statement that matters | see [What to do about untracked statements](../adopting.md#what-to-do-about-untracked-statements) |
| `no statements on the 2 watched tables yet` | your code does not run through the monitor. Check that the pool is wrapped |
| `not watched: ...` (with `WatchAll`) | the table has no primary key, or is partitioned. IsoWatch cannot follow it |

A race in a statement that is not tracked is not found. So "no alerts" only means something
together with this number.

## 3. Fix what is easy

Most lost updates need one changed statement. [Fix a race](fix-a-race.md) has the five fixes and shows
how to test them.

Some alerts are not bugs for you, for example a "last seen" time. Tell IsoWatch to
[ignore](../concepts/anomalies.md#ignore-what-you-accept) them now. If you do not, step 5 protects
them too, and you pay for that with retries.

## 4. Protect one name, on every replica

Use this for a race that you cannot fix today. A protected name runs at SERIALIZABLE, and IsoWatch
retries it when PostgreSQL rejects it.

<div class="iw-steps" markdown>

1.  **Check that the code may run more than once.** The function you give to `mon.Do` (or
    `mon.DoSQL`) can be called again. Move emails, payments and calls to other services out of it, to after
    `Do` has returned.

2.  **Let every replica read the same list.** The list is a small table. This changes nothing yet,
    because the table is empty:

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

    If the table does not exist yet, create it with the SQL from
    [The table](../production.md#the-table), or call `store.CreateTable(ctx)` once.

3.  **Protect the name, with SQL.** No deploy is needed:

    ```sql
    INSERT INTO isowatch_protected (name, reason)
    VALUES ('deposit', 'issue cf503ce7, protected by hand');
    ```

    Every replica reads the table every 5 seconds (`ProtectionPoll`).

4.  **Check it.** `mon.Protected()` returns `[deposit]` on each replica.

</div>

**Undo:** delete the row. Within 5 seconds the name runs at its normal level again.

```sql
DELETE FROM isowatch_protected WHERE name = 'deposit';
```

!!! warning "Protect every transaction that takes part"

    Look at the names in the alert. If `deposit` and `withdraw` raced, protect both. A protected
    transaction is not safe from one that is not protected.

### What we measured

One program with two replicas: two pools, two monitors and one table. Together they made 640 deposits with
16 workers, all on **one** row. This is harder than normal traffic. Two runs:

| | Deposits lost | Alerts | Retries | Time |
|---|---|---|---|---|
| Only watch | <mark>600</mark>, <mark>600</mark> | 238, 238 | 0 | 0.26 s, 0.25 s |
| `deposit` protected by hand | 0, 0 | 0, 0 | 214, 169 | 0.53 s, 0.41 s |

No call failed. After the `DELETE`, both replicas had an empty list again.

## 5. Protect every name that races

When step 4 has worked for a while, let IsoWatch write the names. There are two places to do it:

=== "In the collector"

    Best with many replicas, because the collector sees all of them:

    ```yaml title="config.yaml"
    processors:
      isowatch:
        protection:
          dsn: ${env:ISOWATCH_PROTECTION_DSN}
          duration: 24h
    ```

    The apps keep the `ProtectionStore` from step 4. After one run of the demo bank against this
    config, the table held:

    ```text
    name       | deposit
    reason     | isowatch: lost-update on public.accounts (issue cf503ce7e34c128b, trace f0f3021c0cc12ab8ef112c40707c2a0b)
    added_at   | 2026-12-24 05:19:21.721522+00
    expires_at | 2026-12-25 05:19:21.705654+00
    ```

=== "In the app"

    For an app that checks inside its own process:

    ```go
    var mon *capture.Monitor
    sink := capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
        slog.Warn("race", "kind", a.Kind, "names", a.Names(), "summary", a.Summary)
        mon.ProtectFrom(a)
    })
    ```

    Set `ProtectFor: 24 * time.Hour` in `capture.Config` to let the protection end.

**The first race still costs you.** IsoWatch acts after it has seen one. In our two runs the first 640
deposits lost 25 and 36. The next 640 lost 0.

**Let it end.** With 24 hours, a race that you have fixed needs no cleanup. If it is not fixed, the next
one protects the name again. See
[Protection that ends](../concepts/protection.md#protection-that-ends).

**Undo:** remove `protection.dsn` or the `ProtectFrom` call, and then empty the table.

## What to watch after each step

| Look at | Good | Not good |
|---|---|---|
| `isowatch_lost_writes` | stops growing once the name is protected | still grows: another transaction in the race is not protected, or has no name |
| `isowatch_transactions` | grows | stands still: IsoWatch sees nothing, so silence means nothing |
| `mon.Stats().Retried` | small next to `Committed` | close to `Committed` or above: many calls meet on one row. [Fix the code](fix-a-race.md) |
| Errors with code 40001 in your app | none | a call used up `MaxRetries`, or a protected transaction does not run with `Do` or `DoSQL` |
| Response time of the protected calls | a little higher | much higher: they wait for each other. Fix the code |
| `isowatch_notifications_dropped` | not there | names were lost on the way to the table |

The `isowatch_*` metrics come from the collector. [Metrics and alerts](../alerts.md) has alert rules for
them.

Protection does not remove the bug. A name in the table is a race that is still in your code.

## Where to go next

<div class="iw-next" markdown>
[Fix a race <span>So that you do not need protection</span>](fix-a-race.md)
[Protection <span>What it promises, and what it does not</span>](../concepts/protection.md)
[In production <span>Replicas, sampling, several databases</span>](../production.md)
[Metrics and alerts <span>What to do when one fires</span>](../alerts.md)
</div>
