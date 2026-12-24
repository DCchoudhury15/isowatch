# Lost update

Two requests read the same row, and both save a new value. The second one overwrites the first. The
first change is lost.

## How it happens

Many apps have code like this:

```sql
SELECT balance FROM accounts WHERE id = 1;       -- 100
-- the app adds 50
UPDATE accounts SET balance = 150 WHERE id = 1;
```

It works when one person uses it. It fails when two requests run at the same moment:

| Step { .iw-n } | Request A adds 50 | Request B adds 30 | Balance |
|---|---|---|---|
| 1 | reads 100 | | 100 |
| 2 | | reads 100 | 100 |
| 3 | saves 150, gets OK | | 150 |
| 4 | | saves 130, gets OK | <mark>130, should be 180</mark> |

A transaction does not stop this. PostgreSQL's normal setting, called READ COMMITTED, allows it.

## Try it yourself

The account holds 100. A adds 50 and B adds 30. Click the buttons in any order.

<div class="iw-play">
  <div class="iw-modes">
    <button type="button" data-mode="read-write">Read, then save</button>
    <button type="button" data-mode="for-update">Read with FOR UPDATE</button>
    <button type="button" data-mode="relative">One update</button>
  </div>
  <div class="iw-table">
    <div class="iw-lane a">
      <p><b>A</b> adds 50</p>
      <ol></ol>
      <button type="button">Run A's next line</button>
    </div>
    <div class="iw-lane b">
      <p><b>B</b> adds 30</p>
      <ol></ol>
      <button type="button">Run B's next line</button>
    </div>
    <div class="iw-row">
      <p class="iw-balance">In the account: <b>100</b></p>
      <ol class="iw-versions"></ol>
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

We ran every order on a real PostgreSQL 18 with IsoWatch. The balance and the alert were the same as
here.

## How IsoWatch sees it

PostgreSQL gives every saved version of a row a number. In the example:

- B **read** version 760.
- A saved version 761.
- B **replaced** version 761.

B replaced a version that it never read. That is the proof. The numbers come from PostgreSQL, so this is
not a guess.

IsoWatch also counts how many writes were lost. In our [tests](../results.md), its count was the same as the
number missing in the database every time.

## How to fix it

| Fix | Example | Use it when |
|---|---|---|
| **One update** | `SET balance = balance + 50` | SQL can work out the new value. This is the simplest fix |
| **Lock the row when you read it** | `SELECT ... FOR UPDATE` | your code needs the value first |
| **Stricter setting, with retries** | SERIALIZABLE | many rows are involved |

[Fix the bug](../recipes/fix-a-race.md) shows the code for each one.

## When it is not a bug

Sometimes the newest value should win, for example for a "last seen" time. Then tell IsoWatch to
[ignore](anomalies.md#ignore-what-you-accept) that table.
