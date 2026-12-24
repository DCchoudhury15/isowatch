---
title: IsoWatch
hide:
  - navigation
  - toc
---

<div class="iw-hero" markdown>

# Find the write that went missing

Two requests change the same row at the same moment. Both get OK, and one
change is gone. PostgreSQL does not call that an error. IsoWatch sees it
happen in your live traffic and names the two requests and the SQL.

[Run the demo](quickstart.md){ .md-button .md-button--primary }
[How it works](how-it-works.md){ .md-button }

</div>

## Lose a deposit yourself

An account holds 100. Request A adds 50, request B adds 30. Press the buttons in
any order.

<div class="iw-play">
  <div class="iw-modes">
    <button type="button" data-mode="read-write">Read, then write</button>
    <button type="button" data-mode="for-update">Read with FOR UPDATE</button>
    <button type="button" data-mode="relative">One relative UPDATE</button>
  </div>
  <div class="iw-table">
    <div class="iw-lane a">
      <p><b>A</b> deposits 50</p>
      <ol></ol>
      <button type="button">Run A's next line</button>
    </div>
    <div class="iw-row">
      <p class="iw-balance"><b>100</b> in the account</p>
      <ol class="iw-versions"></ol>
    </div>
    <div class="iw-lane b">
      <p><b>B</b> deposits 30</p>
      <ol></ol>
      <button type="button">Run B's next line</button>
    </div>
  </div>
  <div class="iw-end">
    <div>
      <p class="iw-say" aria-live="polite"></p>
      <p class="iw-score"></p>
    </div>
    <button type="button" class="iw-again" hidden>Start again</button>
  </div>
</div>

This follows PostgreSQL's default isolation level, READ COMMITTED. Every order
you can play here was also run on a real PostgreSQL 18 with IsoWatch watching,
and it gave the same balance and the same alert.

## What happens to one statement

Your code stays the same. This is what IsoWatch does around it.

<div class="iw-walk" markdown>
<ul class="iw-names" role="tablist">
  <li><button type="button" role="tab">Add a column</button></li>
  <li><button type="button" role="tab">Ask what was replaced</button></li>
  <li><button type="button" role="tab">Hide the extras</button></li>
  <li><button type="button" role="tab">Write a record</button></li>
  <li><button type="button" role="tab">Look for a circle</button></li>
  <li><button type="button" role="tab">Tell you</button></li>
</ul>
<div class="iw-parts" markdown>
<div class="iw-part" role="tabpanel" markdown>

### Add a column

Every row in PostgreSQL carries a hidden number, `xmin`: the id of the
transaction that wrote this version of the row. IsoWatch adds it to your
`SELECT`, so it knows **which version you read**.

```sql
SELECT balance, accounts.xmin::text AS __isowatch_0, accounts.id::text AS __isowatch_1
FROM accounts WHERE id = $1
```

</div>
<div class="iw-part" role="tabpanel" markdown>

### Ask what was replaced

PostgreSQL 18 can return the old row of an `UPDATE`. IsoWatch asks for its
number, so it knows **which version you replaced**.

```sql
UPDATE accounts SET balance = $1 WHERE id = $2
RETURNING old.xmin::text, old.id::text, new.xmin::text, new.id::text
```

</div>
<div class="iw-part" role="tabpanel" markdown>

### Hide the extras

The extra columns are taken out before your code sees the result. `Scan`, the
column list and the row count are exactly what they were.

```go
tx.QueryRow(ctx, "SELECT balance FROM accounts WHERE id = $1", id).Scan(&balance)
// one column in, one value out
```

</div>
<div class="iw-part" role="tabpanel" markdown>

### Write a record

When the transaction commits, IsoWatch keeps a short note of it. A transaction
that rolls back leaves nothing.

```text
Transaction B
  read  accounts(1) at version 760
  wrote accounts(1): replaced version 761, created version 762
```

</div>
<div class="iw-part" role="tabpanel" markdown>

### Look for a circle

B read version 760, but replaced 761. So B came *after* A, because it replaced
what A wrote. And B came *before* A, because it never saw what A wrote. Both
cannot be true. That circle is the proof of a lost update.

```text
A wrote 761, B replaced it        A is before B
B read 760, A replaced it         B is before A
```

</div>
<div class="iw-part" role="tabpanel" markdown>

### Tell you

The alert names the transactions, their request traces, the SQL that read and
wrote the row, and the change that fixes it.

```text
ANOMALY lost-update: Lost update on public.accounts(1): a transaction wrote this
row based on an old read and replaced 1 newer version(s) it never saw.
    fix: Lock the rows when you read them: add FOR UPDATE to
    "SELECT balance FROM accounts WHERE id = $1". Or write it as one relative update ...
```

</div>
</div>
</div>

## Pick how to add it

<div class="grid cards" markdown>

-   **Your app is in Go**

    Wrap your pgx pool, or your `database/sql` driver (GORM and sqlx too). Your
    queries stay as they are.

    [Go apps](adopting.md)

-   **Your app is in any other language**

    Put the proxy in front of PostgreSQL and change the connection string.
    Nothing else changes.

    [The proxy](proxy.md)

-   **You want it in your tests first**

    Run a function 20 times at once. The test fails if two of the calls lose
    data, and prints the SQL.

    [Tests and CI](testing.md)

-   **You run many services**

    Every app sends its records to one collector. It checks them together, and
    sends metrics, alerts and Slack messages.

    [The collector](collector.md)

</div>

!!! note "What you need"

    PostgreSQL 18 or newer, because older versions cannot return the old row of
    an update. For tests, only the test database has to be 18. IsoWatch reports
    only what PostgreSQL's own version numbers prove, so it can miss a race in a
    statement it could not follow. [Limitations](limitations.md) lists them.

## Where to go next

<div class="iw-next" markdown>
[See it catch 183 lost deposits <span>5 minutes, on your laptop</span>](quickstart.md)
[You got an alert. Fix it <span>The five fixes, and when to use which</span>](recipes/fix-a-race.md)
[Watch first, then protect <span>A careful way into production</span>](recipes/watch-then-protect.md)
[Is this a real problem? <span>Who lost money to it</span>](market-validation.md)
[How was this measured? <span>Every number, and how to repeat it</span>](results.md)
[Every setting <span>Library, collector and proxy</span>](reference/configuration.md)
</div>
