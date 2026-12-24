# Protect it until you fix it

You found a bug, but you cannot fix the code today. IsoWatch can stop the losses until then.

It runs the code that has the bug at PostgreSQL's strictest level, SERIALIZABLE. PostgreSQL then refuses a transaction that would lose
data, and IsoWatch runs it again. All other code runs as before.

Protection is **off** until you turn it on. It works only with the Go library, not with the proxy.

## Turn it on

1. **Give each kind of work a name,** for example `deposit`. Only code with a name can be protected.
2. **Call `ProtectFrom`** when you get an alert.
3. **Run your code with `mon.Do`.** It repeats a transaction that PostgreSQL refused. With `database/sql`, use `mon.DoSQL`.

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

!!! warning "Your function can run more than once"

    Do not send an email, charge a card or call another service inside it. Do that after `Do` has returned.

If you already know which code has the bug, you do not need to wait for an alert:

```go
mon.Protect("deposit", "withdraw")
```

If your app runs on several servers, they must share the list of names. See
[Production setup](../production.md#2-share-protection-across-replicas).

## What happens

```mermaid
%%{init: {"sequence": {"mirrorActors": false, "actorMargin": 50, "width": 150, "messageFontSize": 16, "actorFontSize": 17, "noteFontSize": 15}, "themeVariables": {"actorLineColor": "#8a8594"}}}%%
sequenceDiagram
    participant A as Your code
    participant I as mon.Do
    participant P as PostgreSQL
    A->>I: deposit 30
    I->>P: read 100, save 130
    P-->>I: refused (error 40001)
    Note over I: waits a moment, tries again
    I->>P: read 150, save 180
    P-->>I: OK
    I-->>A: OK
```

The second try reads the new balance, so nothing is lost.

`Do` tries again up to 20 times. After that, your code gets the error.

## What it does not do

- **It does not stop the first loss.** IsoWatch must see a problem before it can act.
- **It does not protect code that never had an alert,** even if that code has the same bug.
- **It does not protect code without a name.**
- **It does not repeat transactions that you start with `Begin` or `db.BeginTx`.** They run at SERIALIZABLE, but your code must handle error
  40001 itself.

Protection works only between transactions that **all** use it. If `deposit` and `withdraw` clash, both must be protected. `ProtectFrom` does
this for you.

## What it costs

Requests that change the same row wait for each other, and some run again.

| Test | Result |
|---|---|
| 16 workers on 10,000 different rows | about 2 repeats for every 100 transactions |
| 16 workers on **one** row | 0.2 to 2.6 repeats for each transaction |
| the [demo](../quickstart.md), 200 deposits on one row | 3.5 seconds with protection, 2.2 without |

**If many requests change the same row,** 20 tries can be too few. In our test with 16 workers on one row, up to 3 in 100 calls gave up and
returned error 40001. They changed nothing, so no data was lost. With 200 tries, none gave up:

```go
capture.Config{
    // ...
    MaxRetries: 200,
}
```

[Fixing the code](../recipes/fix-a-race.md) is still better. Most fixes need no repeats.

## Turn it off again

Protection stays on until you call `mon.Unprotect("deposit")`, or until the app restarts.

It can also end by itself:

```go
capture.Config{
    // ...
    ProtectFor: 24 * time.Hour,
}
```

The 24 hours start again with each new alert. So if you fixed the bug, protection ends. If you did not, the next alert turns it on again.

`mon.Protected()` shows what is protected now.
