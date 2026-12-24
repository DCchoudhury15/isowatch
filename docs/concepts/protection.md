# Protection

!!! abstract "In short"

    PostgreSQL's strictest level, SERIALIZABLE, stops every race that IsoWatch finds, but your
    code must then retry some transactions. IsoWatch can use that level only for the kinds of
    transaction that have really raced, and do the retries. Protection is off until you turn it on.

## What happens to each transaction

You give each kind of transaction a name, for example `deposit`. IsoWatch keeps a list of protected
names. Before each transaction it looks at the list:

```mermaid
flowchart TB
    S["mon.Do<br/>named deposit"]:::pg
    Q("Is deposit protected?"):::iw
    N["Run at your<br/>normal level"]:::pg
    P["Run at SERIALIZABLE,<br/>retry if rejected"]:::ok
    C("Did it race?"):::iw
    L["Alert. Protect<br/>every name in it"]:::iw
    D["Nothing to do"]:::pg
    S --> Q
    Q -->|no| N
    Q -->|yes| P
    N --> C
    C -->|yes| L
    C -->|no| D
    L -.->|"from now on"| Q
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

Everything else keeps running at your normal level.

## Turn it on

<div class="iw-steps" markdown>

1.  **Name your transactions.** One name for each kind of work, not for each request. Only named
    transactions can be protected.

2.  **Protect the names of each anomaly.** Call `ProtectFrom` where you get the alert.

3.  **Run the work with `Do`.** `Do` starts the transaction, commits it, and retries it when it is protected
    and PostgreSQL rejects it. With `database/sql`, use `DoSQL`.

</div>

```go
var mon *capture.Monitor
sink := capture.NewCheckerSink(checker.Options{}, func(a checker.Anomaly) {
    log.Println(a.Kind, a.Summary)
    mon.ProtectFrom(a)
})

mon, err := capture.New(ctx, pool, capture.Config{
    Tables: []string{"accounts"},
    Sink:   sink,
})
if err != nil {
    return err
}

err = mon.Do(ctx, pool, pgx.TxOptions{}, func(tx *capture.Tx) error {
    var balance int
    if err := tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance); err != nil {
        return err
    }
    _, err := tx.Exec(ctx, "UPDATE accounts SET balance = $1 WHERE id = $2", balance+amount, id)
    return err
}, capture.WithName("deposit"))
```

`ProtectFrom` returns the names that are new on the list. It also returns whether **every** transaction in the
circle had a name. If one had none, it cannot be protected, and the race can happen again.

With many replicas, let the [collector](../collector.md#protection-from-the-collector) decide what to protect, and let
every replica read the same list from a table: see
[Share protection across replicas](../production.md#2-share-protection-across-replicas).

### Why every transaction in the circle

PostgreSQL gives the SERIALIZABLE promise only between transactions that **all** use it. If `deposit`
runs at SERIALIZABLE and `withdraw` does not, `withdraw` can still wipe out a deposit. IsoWatch sees
all sides of a circle, so it protects all of them.

### What a retry looks like

```mermaid
%%{init: {"sequence": {"mirrorActors": false, "actorMargin": 50, "width": 150, "messageFontSize": 16, "actorFontSize": 17, "noteFontSize": 15}}}%%
sequenceDiagram
    participant A as Your code
    participant I as mon.Do
    participant P as PostgreSQL
    A->>I: deposit
    I->>P: BEGIN SERIALIZABLE
    I->>P: read 100, write 130
    P-->>I: error 40001
    Note over I: rolls back, waits a moment
    I->>P: BEGIN SERIALIZABLE
    I->>P: read 150, write 180
    P-->>I: COMMIT
    I-->>A: OK
```

The second try reads the new balance. That is why nothing is lost.

`Do` retries on error 40001 (PostgreSQL rejected the transaction) and 40P01 (a deadlock). It waits a
short, random time that grows with each try, up to 64 ms. It tries again at most `Config.MaxRetries` times, 20 by
default. After that your code gets the error.

!!! danger "Your function can run more than once"

    Do not send an email, charge a card or call another service inside it. Do that after `Do` has
    returned without an error.

## What it promises

- **It stops the races it has seen**, between the kinds of transaction it has seen in them.
- **No update is lost between protected transactions.** In the
  [test](../results.md#4-does-protection-stop-the-losses), 16 workers lost 16 of 640 additions before
  IsoWatch noticed, and 0 of 640 after.

What it does not promise:

- **The first one still happens.** IsoWatch must see a race before it can act. Transactions that are
  already running at that moment finish at their old level.
- **A name that never raced is not protected**, even if its code could race. The list is based on what
  happened. It is not a proof that the rest is safe.
- **A transaction without a name is never protected.**
- **Only `Do` and `DoSQL` retry.** With `Begin` or `db.BeginTx`, a protected transaction does run at SERIALIZABLE,
  but your code must handle error 40001.
- **The proxy does not protect.** It cannot run your code again.
- **`unexpected` alerts are not acted on.** A stricter level would not have stopped them.

## What it costs

Protected transactions that touch the same row take turns. You pay with retries and waiting.

| Measured | Result |
|---|---|
| 16 workers, each transaction on one of 10,000 rows | about 2 retries for every 100 transactions |
| 16 workers, all on **one** row, no pause | 0.2 to 2.6 retries for each transaction. More when the machine is busy |
| [The demo](../quickstart.md): 200 deposits on one row, 20 at a time | 2.2 seconds with the bug, 3.5 with protection, 3.4 with `FOR UPDATE` |

**Very hot rows can run out of retries.** With all 16 workers on one row, we counted how many calls
gave up and returned error 40001:

| `MaxRetries` | Runs | Gave up in one run |
|---|---|---|
| 20 (the default) | 12 runs of 5,120 calls | 31 to 162, up to about 3 in 100 |
| 50 | 8 runs of 5,120 calls | 4 to 21 |
| 200 | 16 runs of 1,280 calls | 0 |

No update was lost in any of these runs. A call that gives up returns an error and changes nothing.
(PostgreSQL 18.6 in Docker, on a laptop with 12 cores. The highest numbers came while the laptop was
busy with other work.)

So if many requests change the same row at the same time, raise `MaxRetries`:

```go
capture.Config{
    // ...
    MaxRetries: 200,
}
```

A longer wait between the tries is not the answer. In an earlier test it did not help, and it made the
slowest transactions up to 4 times slower.

Better still, [fix the code](../recipes/fix-a-race.md). A relative update or a `FOR UPDATE` needs no retries.

## Protection that ends

By default a name stays protected until you call `mon.Unprotect("deposit")`. Without a shared table the
list is only in memory, so a restart clears it too.

With `ProtectFor`, protection ends by itself:

```go
capture.Config{
    // ...
    ProtectFor: 24 * time.Hour,
}
```

The time starts again with each new anomaly. When it is over, the name runs at your normal level
again.

- **You fixed the race:** nothing more happens. There is nothing to clean up.
- **You did not:** IsoWatch sees it again and protects the name again. That costs one more bad result.

The collector has the same setting, [`protection.duration`](../collector.md#protection-from-the-collector).

## Known races

If you already know that two kinds of transaction race, do not wait for the first alert. Protect them
when the app starts:

```go
mon.Protect("deposit", "withdraw")
```

Names that you give to `Protect` have no end, also with `ProtectFor`. `mon.Protected()` lists what is
protected now.

This is useful for a race that you found in a [test](../testing.md) and cannot fix today.

## Where to go next

<div class="iw-next" markdown>
[Watch first, then protect <span>A careful way into production</span>](../recipes/watch-then-protect.md)
[Fix a race <span>So that you do not need protection</span>](../recipes/fix-a-race.md)
[In production <span>One list for all replicas</span>](../production.md#2-share-protection-across-replicas)
</div>
