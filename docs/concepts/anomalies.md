# Read the alert

An alert tells you what happened, which requests did it, and how to fix it.

## A real alert

```text
ANOMALY lost-update: Lost update on public.accounts(1): a transaction wrote this
row based on an old read and replaced 1 newer version(s) it never saw.

  deposit (txn 75d0a9c6) in trace 77c63e5e read public.accounts(1) version 3449:
      SELECT balance FROM accounts WHERE id = $1
  deposit (txn 95392cf0) in trace 3eed3a5c replaced public.accounts(1) version 3449:
      UPDATE accounts SET balance = $1 WHERE id = $2
  deposit (txn 95392cf0) in trace 3eed3a5c wrote public.accounts(1) version 3450:
      UPDATE accounts SET balance = $1 WHERE id = $2
  deposit (txn 75d0a9c6) in trace 77c63e5e replaced public.accounts(1) version 3450:
      UPDATE accounts SET balance = $1 WHERE id = $2

  fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM
  accounts WHERE id = $1". Or write it as one relative update (for example SET
  balance = balance + $1) instead of reading and then writing. Or run these
  transactions at REPEATABLE READ or SERIALIZABLE and retry when PostgreSQL
  returns error 40001.
```

We added line breaks, so it is easier to read.

In plain words:

1. Deposit `75d0a9c6` read the balance.
2. Deposit `95392cf0` changed the balance.
3. Deposit `75d0a9c6` saved its own number over it. It never saw the change.

So the change from `95392cf0` is lost.

## What each part means

| Part | Meaning |
|---|---|
| `lost-update` | the [kind](#the-kinds) of problem |
| `public.accounts(1)` | the table, and the primary key of the row. The key is a short code unless you turn on [real keys](../how-it-works.md#your-data-stays-private) |
| `deposit` | the [name](../adopting.md#3-give-each-kind-of-work-a-name) you gave this kind of work |
| `txn 75d0a9c6` | one transaction. IsoWatch makes this number |
| `trace 77c63e5e` | the request. Search for it in your tracing tool |
| `read`, `wrote`, `replaced`, `missed` | what the transaction did with the row |
| `version 3449` | the version of the row |
| `SELECT balance ...` | the SQL, without your values |
| `fix:` | what to change |

Next: [Fix the bug](../recipes/fix-a-race.md).

## The kinds

| Kind | What happened | Read more |
|---|---|---|
| `lost-update` | a change was overwritten | [Lost update](lost-update.md) |
| `write-skew` | two requests each decided on data that the other was changing. Double bookings are here too | [Write skew](write-skew.md) |
| `G-single` | a request used old data, for example a count that missed a row | [Wrong counts](phantoms.md#wrong-count) |
| `G2-item`, `G2` | like write skew, but with three or more requests | |
| `G1c`, `G0` | something that PostgreSQL should never allow | |

The names with a G come from database research.

**`unexpected`:** the isolation level should have stopped this. Most likely, IsoWatch could not see some of your SQL. Look at the
[report](../adopting.md#4-check-what-isowatch-can-see) first.

## Ignore what you accept

Some alerts are not a problem for you. For a "last seen" time, the newest value should win.

=== "In Go"

    ```go
    sink := capture.NewCheckerSink(checker.Options{
        IgnoreNames:  []string{"touch-last-seen"},
        IgnoreTables: []string{"sessions", "audit.log"},
    }, onAnomaly)
    ```

=== "In the collector"

    ```yaml title="config.yaml"
    processors:
      isowatch:
        ignore_names: [touch-last-seen]
        ignore_tables: [sessions, audit.log]
    ```

=== "With the proxy"

    The proxy cannot ignore alerts itself. Send its records to a [collector](../collector.md) and set the rules there.

- A **name** is ignored when **any** transaction in the alert has it.
- A **table** is ignored only when **every** row in the alert is in an ignored table.

## Alerts and lost writes

There are often more alerts than lost writes. One bad write can clash with several others, and each clash is one alert. In the
[demo](../quickstart.md), 183 lost deposits gave 199 alerts.

So IsoWatch also counts the lost writes on their own:

- in Go: `sink.Checker().LostWrites()`
- in the collector: the metric [`isowatch_lost_writes`](../alerts.md#the-metrics)

A wrong count (`G-single`) gives an alert, but does not add to this number.

## How long IsoWatch remembers { #memory }

IsoWatch keeps each transaction for 2 minutes after it is done, and then forgets it. This time is called the **window**.

If you have transactions that run longer than 2 minutes, make the window longer:

- in Go: `checker.Options{Window: 5 * time.Minute}`
- in the collector: `window: 5m`

A longer window needs more memory: about 930 bytes for each transaction.

??? note "How it decides"

    From each pair of steps, IsoWatch learns which transaction came first. For example, if A read a row and B replaced it, then A came
    before B.

    If A came before B, and B also came before A, there is a problem. No order of the two could give this result. That is what an alert
    is. Such a circle can have more than two transactions.

    There are four kinds of links between two transactions. Three are from a
    [1999 thesis by Atul Adya](../prior-art.md):

    | Link | What it means |
    |---|---|
    | `wr` | A wrote a row, B read it. A came first |
    | `ww` | A wrote a row, B replaced it. A came first |
    | `rw` | A read a row, B replaced it. A came first |
    | `rw-pred` | A searched and missed a row that B was adding. A came first |

    Records can arrive late and in any order. The result is the same.

??? note "The alert in Go code"

    Your function gets a `checker.Anomaly`:

    | Field | Meaning |
    |---|---|
    | `Kind` | the kind |
    | `Summary` | one or two sentences about what happened |
    | `Steps` | the steps, with the SQL |
    | `Fix` | what to change |
    | `Names()` | the names of the transactions |
    | `TraceIDs()` | the trace ids of the requests |
    | `SkippedVersions` | for a lost update: how many newer versions were overwritten |
    | `Phantom` | true if a new row was missed |
    | `Unexpected` | true if the isolation level should have stopped it |

    From the collector you get the same parts as a [span](../reference/spans-and-metrics.md#isowatchanomaly).
