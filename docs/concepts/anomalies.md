# What an alert says

!!! abstract "In short"

    An alert names the kind of bug, the row, the transactions, the SQL of each step, and a
    fix. Every line is something that happened, taken from PostgreSQL's own numbers. This
    page explains each part, and how to silence the races you accept.

## One real alert, part by part

```text
ANOMALY lost-update: Lost update on public.accounts(1): a transaction wrote this row
based on an old read and replaced 1 newer version(s) it never saw.
    deposit (txn 75d0a9c6) in trace 77c63e5e read public.accounts(1) version 3449: SELECT balance FROM accounts WHERE id = $1
    deposit (txn 95392cf0) in trace 3eed3a5c replaced public.accounts(1) version 3449: UPDATE accounts SET balance = $1 WHERE id = $2
    deposit (txn 95392cf0) in trace 3eed3a5c wrote public.accounts(1) version 3450: UPDATE accounts SET balance = $1 WHERE id = $2
    deposit (txn 75d0a9c6) in trace 77c63e5e replaced public.accounts(1) version 3450: UPDATE accounts SET balance = $1 WHERE id = $2
    fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM accounts WHERE id = $1".
    Or write it as one relative update (for example SET balance = balance + $1) instead of reading and
    then writing. Or run these transactions at REPEATABLE READ or SERIALIZABLE and retry when PostgreSQL
    returns error 40001.
```

**The first sentence is the kind and the summary.** The kind is `lost-update`. The row is the one with key 1
in `public.accounts`. One newer version was wiped out.

**The four lines that start with `deposit` are the steps.** Each one is one action by one transaction:

| Part of the first step | What it is |
|---|---|
| `deposit` | the [name](../adopting.md) you gave this kind of transaction |
| `txn 75d0a9c6` | this one transaction. The number is from IsoWatch, not from PostgreSQL |
| `trace 77c63e5e` | the request, as your tracing tool knows it |
| `read` | what it did: `read`, `wrote`, `replaced` or `missed` |
| `public.accounts(1)` | the table and the primary key. The key is a hash unless you turn on [raw keys](../how-it-works.md#privacy) |
| `version 3449` | the [row version](row-versions.md) |
| `SELECT balance ...` | the SQL, with its values taken out |

**`fix:` is what to change.** IsoWatch knows which read was old, so it can name the statement to
change. [Fix a race](../recipes/fix-a-race.md) helps you choose.

### Read the steps in pairs

Two steps make one link between two transactions. Both steps of a pair name the same version.

```mermaid
flowchart LR
    A["txn 95392cf0<br/>wrote 3450"]:::a
    B["txn 75d0a9c6<br/>read 3449,<br/>replaced 3450"]:::b
    A -->|"steps 3 and 4:<br/>it wrote 3450,<br/>the other replaced it"| B
    B -->|"steps 1 and 2:<br/>it read 3449,<br/>the other replaced it"| A
    classDef a fill:#2a2013,stroke:#f3bf73,stroke-width:1.5px,color:#f5f1f8
    classDef b fill:#12242c,stroke:#85cbe8,stroke-width:1.5px,color:#f5f1f8
```

An arrow means "came before". When the arrows make a circle, the transactions could not have run one
after another in any order. **That circle is the anomaly.** An alert is always one circle.

There are four kinds of link. Three come from a well known
[1999 thesis by Atul Adya](../prior-art.md) on isolation levels. The fourth is the same idea for a
[row that was missed](phantoms.md).

| Link | The two steps | What it proves |
|---|---|---|
| `wr` | A wrote it, B read it | A came before B |
| `ww` | A wrote it, B replaced it | A came before B |
| `rw` | A read it, B replaced it | A did not see B's write, so A came before B |
| `rw-pred` | A missed it, B wrote it | A's condition did not find B's row, so A came before B |

## The kinds

| What happened | `kind` | Levels that allow it |
|---|---|---|
| A row was overwritten by a transaction that had read an old version. [Lost update](lost-update.md) | `lost-update` | READ COMMITTED |
| Two transactions each decided on data that the other one was changing. [Write skew](write-skew.md). A [double booking](phantoms.md#check-then-insert) is one too | `write-skew` | READ COMMITTED, REPEATABLE READ |
| One transaction worked with data that was partly old. For example a [stale count](phantoms.md#a-count-that-missed-a-row) was saved, or a report read one row before a transfer and one after it | `G-single` | READ COMMITTED |
| Like write skew, but the circle has three or more transactions | `G2-item` | READ COMMITTED, REPEATABLE READ |
| The same, and one of them missed a new row | `G2` | READ COMMITTED, REPEATABLE READ |
| Writes got mixed up in a way PostgreSQL never allows | `G1c`, `G0` | none |

The names with a G are the usual names in database research. IsoWatch uses them when there is
no better known word.

**Phantom.** If a transaction in the circle missed a row, the alert also has `"phantom": true`. This can
be with `G-single`, `write-skew` or `G2`.

**Unexpected.** If every transaction in the circle ran at a level that should have stopped it, the alert is
marked `unexpected`, and the summary ends with *This should be impossible at the isolation level
used.* Then either IsoWatch could not see some of the writes, or PostgreSQL has a bug. Look at
the [coverage report](../adopting.md#4-check-what-isowatch-can-see) first.

## What an alert contains

You get an alert in one of three forms: a value in your Go code (`checker.Anomaly`), a line in the
proxy's log, or an `isowatch.anomaly` span from the collector. The parts are the same.

| Part, in Go | Meaning |
|---|---|
| `Kind` | see [the kinds](#the-kinds) |
| `Summary` | what happened, in one or two sentences |
| `Steps` | two for each link, with the SQL |
| `Fix` | the statement to change, and other ways |
| `Names()` | the names of the transactions |
| `TraceIDs()` | the trace of each request. The span also **links** to each one |
| `Edges` | the links of the circle, for programs |
| `SkippedVersions` | for a lost update: how many newer versions the old write wiped out |
| `Phantom` | a new row was missed |
| `Unexpected` | PostgreSQL should have stopped this |

On the span, the same parts are attributes in lower case: `isowatch.anomaly.kind`, `isowatch.anomaly.summary`
and so on. Two are spelled differently: `isowatch.anomaly.traces` and `isowatch.anomaly.skipped_versions`.

The collector puts the span into the trace of the request that completed the circle. It also puts alerts of the
same bug into one **issue**.
[Spans and metrics](../reference/spans-and-metrics.md) has the full list, and
[The collector](../collector.md) explains issues.

## Counting lost writes

An alert is one circle. One old write can make a circle with several other transactions, so there
are often **more alerts than lost writes**. In the [quickstart](../quickstart.md), 183 lost deposits
gave 199 alerts.

So IsoWatch counts the lost writes on their own. For each row it starts at the newest version and
walks back: which read was this write based on, and which write made that version?

```mermaid
flowchart LR
    V1["Version 760<br/>balance 100"]:::ok
    V2["Version 761<br/>balance 150<br/>lost"]:::bad
    V3["Version 762<br/>balance 130<br/>the newest"]:::ok
    V1 -->|"read, then<br/>762 was worked out from it"| V3
    V2 -.->|"replaced by 762,<br/>but never read"| V3
    classDef bad fill:#2e1216,stroke:#ff6a62,stroke-width:1.5px,color:#f5f1f8
    classDef ok fill:#14251a,stroke:#a5d6b2,stroke-width:1.5px,color:#f5f1f8
```

A version on the path is part of the newest value. A version that is **not** on the path, and that a
later writer replaced without seeing it, is lost.

If every request adds 1 to a counter, this number is exactly how many additions are missing. The
[tests](../results.md#1-does-it-count-lost-writes-correctly) compare it with the database.

| Where | How to read it |
|---|---|
| In Go | `sink.Checker().LostWrites()`, or `LostWritesByTable()` |
| In the collector | the metric [`isowatch_lost_writes`](../alerts.md#the-metrics), by table |

- **It counts writes that were based on an old read.** A [stale count](phantoms.md) gives an alert, but
  it does not add to this number.
- **It covers the transactions that are still in memory**, see [below](#memory). The collector's metric keeps
  adding up.
- **It is cheap to ask often.** Only rows with new writes are counted again. If an update changes a
  primary key, the old and the new row are counted together.

## Arrival order does not matter

Records can reach the checker late or in any order, for example from different services.

Each link is looked for from both sides. When a writer arrives, IsoWatch looks for transactions that
read or replaced its versions. When a reader arrives, it looks for the writers. So a circle is
found when its last transaction arrives, whichever that is. The tests try every possible order.

## Memory

Only transactions that overlap in time can form a circle. So IsoWatch keeps each transaction for a while
after its commit, and then forgets it. This time is the **window**, 2 minutes by default.

| Where | Setting |
|---|---|
| In Go | `checker.Options{Window: 5 * time.Minute}` |
| In the collector | `window: 5m` |

!!! warning "Make the window longer than your longest transaction"

    If a transaction runs for 10 minutes, the ones it raced with may be forgotten before it commits.
    Then the race is not found.

The collector needs about 930 bytes for each transaction in the window. So 10,000 transactions per
second need about 1.1 GB. Forgetting is cheap: transactions wait in a queue in the order of their
commit, and only the ones that left the window are touched.

Several databases can share one checker. A version is named by the PostgreSQL cluster, the table, the
key and `xmin`, so rows of two clusters are never mixed up. For copies of one cluster, see
[Several databases](../production.md#3-several-databases).

## Ignore what you accept

Some races are fine. For a "last seen" time, the newest write should win.

=== "In Go"

    ```go
    sink := capture.NewCheckerSink(checker.Options{
        IgnoreNames:  []string{"touch-last-seen"},
        IgnoreTables: []string{"sessions", "audit.log"},
    }, onAnomaly)
    ```

=== "In the collector"

    ```yaml title="collector.yaml"
    processors:
      isowatch:
        ignore_names: [touch-last-seen]
        ignore_tables: [sessions, audit.log]
    ```

=== "With the proxy"

    The proxy has no ignore setting of its own. Send its records to the collector
    (`-sink otlp`) and set the rules there.

The two rules are not the same:

| Rule | An alert is dropped when |
|---|---|
| **Name** | **any** transaction in the circle has an ignored name |
| **Table** | **every** row in the circle is in an ignored table |

Write a table as `table` or `schema.table`.

Dropped alerts are still counted, in `Stats().Suppressed`. In Go, `LostWrites()` also counts lost writes on
ignored tables. The collector's metric leaves out what may belong to an ignored alert.

## Where to go next

<div class="iw-next" markdown>
[Fix a race <span>From the alert to the changed code</span>](../recipes/fix-a-race.md)
[Protection <span>Stop it now, fix it later</span>](protection.md)
[Metrics and alerts <span>Get a message when it happens</span>](../alerts.md)
[Spans and metrics <span>Every attribute and its type</span>](../reference/spans-and-metrics.md)
</div>
