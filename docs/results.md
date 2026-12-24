# Results

!!! abstract "In short"

    IsoWatch counts lost writes exactly, gives no false alarm in the tests, and found a real race in an
    unchanged app. Every number here was measured on a laptop, and each section names the test or the
    command, so you can repeat it. Where it missed something, this page says so.

## The answers first

| Question | Answer | Number |
|---|---|---|
| [Does it count lost writes correctly?](#1-does-it-count-lost-writes-correctly) | Yes, exactly | the same number as the database in 10 of 10 runs, 582 to 602 of 640 lost |
| [Does it raise false alarms?](#2-does-it-raise-false-alarms) | None in the tests | 0 alerts at SERIALIZABLE and with `FOR UPDATE` |
| [Does it catch write skew?](#3-does-it-catch-write-skew) | Yes | at READ COMMITTED and REPEATABLE READ |
| [Does it catch double bookings?](#check-then-insert-a-double-booking) | Almost all | 199 of 199 when all start together, 179 of 182 when the starts are spread |
| [Does protection stop the losses?](#4-does-protection-stop-the-losses) | Yes, after the first ones | 16 of 640 lost before it noticed, then 0 of 640 |
| [What does it cost in the app?](#capture-in-the-app) | A little time for each transaction | 18 to 57 microseconds |
| [How much can one checker take?](#6-speed) | Much more than most apps send | about 330,000 transactions per second on one core |
| [Does it work with real apps?](#8-real-apps-unchanged-through-the-proxy) | Yes, without changing them | Gitea: 98% of the statements followed, a real race found. Listmonk: 79% followed |

## Repeat it

The laptop has 12 cores and runs Linux. PostgreSQL 18.6 runs in Docker.

```bash
make db        # PostgreSQL 18 on port 55432
make test-db   # all tests, also those named on this page
```

The speed numbers come from benchmarks. Their commands are in [section 6](#6-speed). The trials with real apps
have [their own scripts](../examples/trials/README.md).

## 1. Does it count lost writes correctly?

16 workers each add 1 to the same counter 40 times. That is 640 additions. The code has the usual bug: it reads the
value, then writes the value + 1, at READ COMMITTED. Each lost update makes the final value smaller.

We compare what the database lost with what IsoWatch counted.

=== "pgx"

    `TestLostWritesMatchTheMoney` in [capture/integration_test.go](../capture/integration_test.go):

    | Run | Additions | Final value | Lost in the database | Counted by IsoWatch |
    |---|---|---|---|---|
    | 1 | 640 | 58 | 582 | **582** |
    | 2 | 640 | 58 | 582 | **582** |
    | 3 | 640 | 46 | 594 | **594** |
    | 4 | 640 | 44 | 596 | **596** |
    | 5 | 640 | 48 | 592 | **592** |

=== "database/sql"

    `TestSQLTxLostUpdateCountsExactly` in [capture/sqldriver_test.go](../capture/sqldriver_test.go). It uses
    `db.BeginTx` on a connector wrapped by `mon.WrapConnector`:

    | Run | Deposits | Final value | Lost in the database | Counted by IsoWatch |
    |---|---|---|---|---|
    | 1 | 640 | 40 | 600 | **600** |
    | 2 | 640 | 40 | 600 | **600** |
    | 3 | 640 | 38 | 602 | **602** |
    | 4 | 640 | 51 | 589 | **589** |
    | 5 | 640 | 52 | 588 | **588** |

With the fix, `SELECT ... FOR UPDATE`, the first test ends at 640 in every run: 0 lost, 0 counted, 0 alerts.

## 2. Does it raise false alarms?

Three tests check code that is correct. Every alert would be false.

| Case | Alerts |
|---|---|
| **Random transfers at SERIALIZABLE.** 12 workers, 5 accounts. PostgreSQL guarantees that there is no anomaly. About 100 commits and 380 rejected transactions per run | **0** in every run |
| **The lost update, fixed** with `FOR UPDATE` | **0** |
| **The lost update at SERIALIZABLE.** PostgreSQL rejects one transaction with error 40001 | **0** |

The tests are `TestNoFalsePositivesUnderSerializable`, `TestNoFalseAlarmWithForUpdate` and
`TestSerializablePreventsAndStaysQuiet`.

??? note "Two real bugs these tests found"

    Both were found during development. They are fixed, and unit tests cover them.

    - A transaction that updated the same row twice was treated as if it had overwritten the version of
      someone else. It was its own version. This gave false alarms at SERIALIZABLE.
    - When transactions arrived out of order, one kind of link was missed.

## 3. Does it catch write skew?

`TestDetectsWriteSkew`: two doctors are on call, and both leave at the same moment.

| Isolation level | Do both commit? | IsoWatch |
|---|---|---|
| READ COMMITTED | yes, nobody is left on call | **write-skew** |
| REPEATABLE READ | yes, nobody is left on call | **write-skew** |
| SERIALIZABLE | no, PostgreSQL rejects one | nothing, which is correct |

### Check, then insert (a double booking)

`TestCheckThenInsertUnderLoad`: in each round, 8 transactions want the same room at the same moment. Each one looks for a
booking, finds none, and inserts one. IsoWatch must report every round in which the room was booked twice, and
nothing else.

| Check | Rounds | Booked twice | Reported |
|---|---|---|---|
| `SELECT 1 ... LIMIT 1` | 100 | 99 | **99** |
| `SELECT count(*) ...` | 100 | 100 | **100** |
| `SELECT 1 ... LIMIT 1`, starts spread over 4 ms | 100 | 92 | <mark>89</mark> |
| `SELECT count(*) ...`, starts spread over 4 ms | 100 | 90 | **90** |
| `count(*)` after `pg_advisory_xact_lock(room)` | 100 | 0 | **0** |

- **Three rounds were missed.** One booking committed between the check and the insert of the other. Then the
  second `INSERT` can no longer prove that its check missed the first booking. See
  [Limitations](limitations.md#check-then-insert).
- **No round with one booking was ever reported.**
- **Through the proxy,** with a `count(*)` check and 100 rounds of 8: every double booking was reported, in the default
  mode of pgx (100 of 100), in `exec` mode (100 of 100) and in the simple protocol (100 of 100).

The test in the repository runs 30 rounds of the first two cases and the locked case.

## 4. Does protection stop the losses?

`TestProtectionStopsLosses`: the counter with the bug from section 1, with transactions named `incr`. `ProtectFrom` is called
for every anomaly. Then the same code runs again. The test sets `MaxRetries: 200`; the default is 20.

| Phase | Additions | Lost | Anomalies | Retries |
|---|---|---|---|---|
| 1. Until IsoWatch notices | 640 | 16. IsoWatch counted 16 | 16 | |
| 2. Protected | 640 | **0** | **0** | 933 |

The first losses still happen, because IsoWatch must see a race before it can act. After that nothing is lost. The cost is
the retries: the 16 workers take turns on one row. See [Protection](concepts/protection.md#what-it-costs).

## 5. The demo, end to end

`examples/bank`: 200 deposits, 20 at a time, and two doctors who leave at the same moment.

| | Deposits lost | Doctors on call | IsoWatch |
|---|---|---|---|
| Code with the bugs, checked in the app | 183 | none | 199 lost-update alerts, 1 write-skew, 183 lost writes counted |
| Code with the bugs, through the collector, 100 deposits | 91 | none | 99 lost-update spans, 1 write-skew span |
| Code with the bugs, everything in Docker (`make demo-up`) | 182 | none | 198 lost-update spans and 1 write-skew span in Jaeger, 182 lost writes counted |
| Fixed code | 0 | one stays | nothing |
| Code with the bugs, protected (`-auto`) | 18 to 19 | none. The two leave before protection starts | 20 lost-update alerts and 1 write-skew. Then protected, with about 800 to 1,050 retries. All 200 deposits succeed |

- **More alerts than lost writes** is normal. An alert is one circle of transactions, and one old write can form a circle with
  several others.
- **The demo sets `MaxRetries: 100`.** Each deposit holds the one row for 5 ms, 20 at a time. With the default of 20,
  7 to 15 of the 200 protected deposits gave up with error 40001. `load` prints why requests failed.

## 6. Speed

| Part | Measured | About |
|---|---|---|
| [Checker](#checker), one core | 1.7 to 2.0 microseconds per transaction | 500,000 to 600,000 per second |
| [Collector](#collector), one core, with decoding | 3.0 microseconds per transaction | 330,000 per second |
| [Memory of the collector](#collector) | about 930 bytes per transaction in the window | 1.1 GB at 10,000 per second |
| [Your app](#capture-in-the-app), with the database | 18 to 57 microseconds more per transaction | |

### Checker

`go test -bench . -cpu 1 ./checker/`, on one core. The time includes the garbage collection of Go.

| Workload | Time per transaction | About |
|---|---|---|
| Every transaction reads and writes the same row | 1.7 microseconds | 600,000 per second |
| Transactions spread over 10,000 rows | 2.0 microseconds | 500,000 per second |

??? note "Reads by a condition cost nothing when there are none"

    Their indexes are kept next to the main tables and stay empty. The records of the main tables kept
    their size. Measured on one core, 12 runs, old and new code in turn:

    | Workload | Before | After |
    |---|---|---|
    | Spread over 10,000 rows | 1.39 microseconds | 1.39 microseconds |
    | One row | 1.27 microseconds | 1.30 microseconds. The summary of each anomaly checks for the new case |

??? note "How the checker got faster"

    - **Most of its memory holds no pointers.** Each row gets a number the first time it is seen. A
      row version is one 64-bit number: the row number and `xmin`. Transactions, nodes and versions are kept
      in blocks of records that refer to each other by number. The garbage collector of Go must look inside
      memory that holds pointers, and the window can hold millions of transactions. It does not
      look inside these blocks.
    - **Few allocations.** The blocks never move. So each record keeps its first few readers, edges
      and versions in arrays of its own. A usual transaction allocates nothing in the checker.
    - **Lost writes are recounted with numbers.** The recount uses row and version numbers, with buffers
      that are kept between calls. Before, it built new maps with string keys each time.

    The new checker was compared with the old one on 214,848 random transactions: both groupings, out of
    order arrival, forgetting old transactions, several clusters, changed primary keys, deletes and savepoints.
    Every anomaly, step, lost write count and counter was the same.

### Collector

`go test -bench . -cpu 1 ./processor/isowatchprocessor/`: batches of 512 `isowatch.txn` spans. Each one is a read and an
update, spread over 10,000 rows. The time covers decoding each span, checking it and removing it.

- **Speed:** 3.0 microseconds per transaction on one core, about 330,000 per second.
- **Memory:** about 930 bytes per transaction, with the default window of 2 minutes. So 10,000 transactions per second need
  about 1.1 GB (`TestKeepsLittlePerTransaction`).

??? note "Why it was 1.4 KB before"

    A key or a statement that was cut out of the history string of a transaction kept the whole string
    in memory. The checker now copies the few strings it keeps, shares equal statements, and drops the reads
    and writes it has already turned into its own records. That costs about 1% more CPU.

??? note "Decoding on other cores"

    Only the checker must take transactions one at a time. So for a big batch, the collector decodes spans
    on other cores, in chunks of 64, while it checks the chunks that are ready, in their original
    order. The checker sees exactly what it saw before (`TestDecodeAheadKeepsOrder`).

    On the same batches, with all 12 cores and 5 runs each, old and new in turn: **1.81 to 1.56 microseconds per
    transaction** (median), about 640,000 per second. On one core nothing changes.

### Before and after the speed work of December 2026

The same machine, all cores (us = microseconds):

| Case | Before | After |
|---|---|---|
| Collector, per transaction (decode and check) | 8.4 us | 2.7 us |
| Decode one history attribute (read one row, update it) | 5.5 us | 0.7 us |
| Encode it in the app | 1.6 us | 0.5 us |
| Work on the timer (count lost writes, forget old transactions), with 200,000 transactions in the window, each time | 303 ms | 1.0 ms |
| A row read by up to 20,000 transactions per version, per transaction | 30 us | 2.5 us |
| A report that read 5,000 rows and commits after all of them changed | 80 ms | 1.2 ms |
| `SELECT count(*)` over 200,000 rows, followed (without IsoWatch: 14 ms) | 118 ms | 15 ms |

- **The timer matters** because the checker holds one lock while it works. During that time no new transaction can be added.
- **Old and new versions work together.** The new encoder writes the same bytes as before. The decoder uses Go's
  `encoding/json` for anything it does not expect.

### Capture in the app

`go test -bench . ./capture/`: one transaction that reads one row and updates it, against PostgreSQL in Docker on the
same machine. 3,000 transactions, three runs (us = microseconds):

| | Run 1 | Run 2 | Run 3 |
|---|---|---|---|
| Plain pgx | 439 us | 449 us | 446 us |
| With IsoWatch | 496 us | 479 us | 464 us |
| **More** | 57 us | 30 us | 18 us |

So about 20 to 55 microseconds per transaction here. Most of it is the extra columns on each statement, and
parsing SQL the first time it is seen. After that, the plan is cached.

Over a real network, the way to the database takes longer, so the percentage would be smaller. Measure it in your own setup
before you use it in production.

??? note "Without the database: the work for the hidden columns"

    `go test -bench Record ./capture/`. The same machine, old and new code in turn, 8 runs each on
    one CPU, median:

    | Case | Before | After |
    |---|---|---|
    | Read one row and update it (hashed keys, the default) | 3.3 microseconds, 32 allocations | 1.5 microseconds, 11 allocations |
    | The same with `RawKeys` | 1.1 microseconds, 17 allocations | 0.8 microseconds, 11 allocations |
    | A count over 1,000 rows (its list of rows becomes 1,000 reads) | 1.8 ms, 16,013 allocations | 0.5 ms, 1,040 allocations |
    | Read a list of 1,000 rows (`BenchmarkRowList`) | 0.76 ms with `encoding/json`, 9,005 allocations | 0.03 ms, no allocations |

    How:

    - Keys are hashed straight from the bytes PostgreSQL sent.
    - A read and an update of the same row hash the key once.
    - The first statements of a transaction are looked up in a small list, not in a map.
    - `Scan` uses its buffer again.
    - Lists of rows are read by a small parser. It uses `encoding/json` for anything it does not expect.

    The keys are the same as before (`TestKeysAreUnchanged`), and the parser gives what `encoding/json` gives
    (`TestRowListMatchesJSON`). Against the database you do not see this gain: it is smaller than the
    difference between two runs of the benchmark above.

### Statements with values written into the SQL

Some drivers write the values into the SQL, for example with the simple query protocol. Then almost every statement
is a new text, like `UPDATE accounts SET balance = 17 WHERE id = 42`. A cache by text never finds those. To plan one
(parse, change, write the SQL back) takes about 48 microseconds.

Now statements that differ only in their values share one plan, `UPDATE accounts SET balance = $1 WHERE id = $2`. The values of
each statement are put back.

`go test -bench PlanWithConstants ./capture/rewrite/`:

| Case | Before | After |
|---|---|---|
| Plan a statement with new values | 47.7 microseconds, 163 allocations | 0.95 microseconds, 8 allocations |
| Cut out a sqlcommenter comment (proxy) | 5.4 microseconds, 29 allocations | 0.4 microseconds, 3 allocations |

Through the proxy, `go test -bench ReadUpdate ./proxy/`: one transaction that reads a row and updates it, on a watched
table. Old and new code in turn, median of 5 runs (us = microseconds):

| pgx mode | Before | After |
|---|---|---|
| Simple protocol, one client | 1,193 us | 693 us |
| Simple protocol, 24 clients, per transaction | 77.3 us | 59.5 us |
| Prepared statements (the default), one client | 663 us | 650 us. No real change: they were always in the cache |

??? note "Why the shared plan is the right plan"

    The planner treats a value and a parameter the same way. It never reads a value, except a `LIMIT`. These stay part
    of the shared text: values after `LIMIT`, `OFFSET` and `FETCH`, typed values like `DATE '2024-01-01'`, sizes of types like
    `numeric(10, 2)`, and `ORDER BY 1`.

    A text is shared only when it is seen a second time, and only after a check. Its plan, filled in with the
    values of the first statement, must have the same fields as the plan made for that statement, and SQL that the parser of
    PostgreSQL reads as the same tree. Plans with reads by a condition are never shared, because their
    condition ids contain the values.

    `TestSharedPlansMatch` compares the shared plan with a full plan for every statement of two test sets.
    `FuzzSharedPlan` did the same for about 5 million generated statements. We put 12 bugs into this code on purpose, and the
    tests caught 12 of 12.

## 7. SQL rewriting is checked on a real server

`TestRewrittenSQLRunsOnPostgres` sends every changed statement to PostgreSQL 18 and checks that it runs: selects with aliases,
joins, `USING`, `FOR UPDATE`, `ORDER BY`, keys of several columns, updates with `FROM`, deletes, inserts, upserts and
`ON CONFLICT DO NOTHING`.

## 8. Real apps, unchanged, through the proxy

Two open source Go apps ran on PostgreSQL 18.6 through `isowatch-proxy` with `-watch-all`. We did not change a line of
them. We sent many requests at once, with `curl` and `xargs -P`.

| App | Driver | Transactions | Statements followed | Desyncs | Proxy errors |
|---|---|---|---|---|---|
| Gitea 28.4 | xorm + lib/pq | 7,875 | 98% of 9,446 on watched tables. The rest: `DISTINCT` | 0 | 0 |
| Listmonk 6.2, first trial | sqlx + lib/pq | 341 | <mark>42%</mark> of 816. The rest: `WITH` queries | 0 | 0 |

Every request behaved the same as without the proxy. Listmonk is at 79% now, [see below](#listmonk-what-was-missing).

### A real race in Gitea

Gitea keeps counters in parent rows. It works them out again with a count inside an `UPDATE`:

```sql
UPDATE issue SET num_comments =
    (SELECT count(*) FROM comment WHERE issue_id = $1 AND type IN (...))
WHERE id = $2
```

| Load | Should be | What Gitea stored |
|---|---|---|
| 30 comments posted at once to one issue, four runs | 30 | <mark>7, 5, 13 and 6</mark> |
| 30 issues closed at once: `num_closed_issues` of a label, three runs | 30 | <mark>3, 6 and 4</mark> |
| The counters of milestones, built the same way | | right every time |

It also happens when Gitea connects straight to PostgreSQL. So the proxy is not the cause.
[A count that missed a row](concepts/phantoms.md#a-count-that-missed-a-row) explains how it happens.

**In that first run IsoWatch saw nothing.** The missed comment is a new row, and IsoWatch only followed versions of rows it had
seen. That is why it now also records reads by a condition. We ran the same Gitea again through the new proxy:

| Load | Stored count | Real count | IsoWatch |
|---|---|---|---|
| 30 comments on a new issue at once | <mark>4</mark> | 30 | 348 alerts, all on `comment` and `issue`, every one a missed comment |
| 30 issues created, then closed, at once | 125 and 120, right | 125 and 120 | none |

??? note "The 348 alerts, by kind"

    - 28 `G-single`: "Stale value written to public.issue(...)"
    - 319 `write-skew`: two counts that each missed the comment of the other
    - 1 `G2`

    The proxy reports every circle it finds. The collector groups them into issues, one per kind of
    bug.

    The same kind of statement is also found from the pgx library, from `database/sql` (plain and prepared
    statements), and through the proxy in every query mode of pgx: `TestDetectsStaleCount`, `TestSQLStaleCount` and
    `TestStaleCountThroughProxy`, on a real server.

### The label count: a count over a join

The count of closed issues of a label reads two tables, `issue_label JOIN issue`. IsoWatch now
[follows that too](concepts/phantoms.md#a-count-over-a-join). Two runs through the proxy, each with a new label:

| Load | `num_issues`, stored and real | `num_closed_issues`, stored and real | IsoWatch |
|---|---|---|---|
| 30 issues with the label created at once | 30 and 30 | 0 and 0 | none |
| then all 30 closed at once, run 1 | 30 and 30 | <mark>3</mark> and 30 | 382 alerts, all from the count of the label |
| then all 30 closed at once, run 2 | 30 and 30 | <mark>4</mark> and 30 | 372 alerts. 371 of them say to lock the label row at the start of the transaction |

??? note "These alerts, by kind, and the tests"

    - Run 1: 29 "Stale value written to public.label(...)" and 353 write skews (two counts that each missed the
      close of the other).
    - Run 2: 29 stale values, 342 write skews and 1 `G2-item`.

    `TestDetectsStaleJoinCountOnClose` and `TestDetectsStaleJoinCountOnLabel` repeat both ways this count goes wrong, on a
    real server: issues closed at once, and the label put on issues at once. `TestLockedJoinRecountStaysQuiet` checks
    that locking the label row first fixes the count and gives no alert.

### Listmonk: what was missing

Listmonk writes most of its SQL as `WITH` queries. They were not followed, so IsoWatch saw only 42% of its statements. Now it
follows `INSERT`, `UPDATE` and `DELETE` inside `WITH`, and `SELECT ... GROUP BY`. See
[Limitations](limitations.md#with-queries).

One script ran against Listmonk 6.2 through the old proxy and then through the new one, each time with a new container:

| Proxy | Statements followed | Not followed: `WITH` | Not followed: other |
|---|---|---|---|
| Before | 34% (119 of 354) | 214 | 21 |
| After | **79%** (271 of 342) | 53 | 18 |

Both runs: 0 anomalies, 0 proxy errors, 0 desyncs. The 53 `WITH` statements that are left read inside the `WITH` query, for
example the one that loads the lists of each subscriber. IsoWatch leaves those alone
[on purpose](limitations.md#with-queries).

??? note "What the script did, and how the result was checked"

    A new list. 40 subscribers added to it, 20 at a time. The admin pages that list and count lists,
    subscribers, campaigns and templates. The dashboard. An export. A campaign created and edited. 5
    subscribers unsubscribed, blocklisted and deleted.

    Every request returned the same status in both runs: 200, except `maintenance/stats`, a page this version does not
    have, which gave 404 both times. The database ended with what the requests asked for: 39 subscribers on
    the new list, 4 of them unsubscribed. The API of Listmonk listed the same 39.

A later run of the published script, on 7 December 2026, followed 83% (267 of 320). The
[scripts](../examples/trials/README.md) repeat both trials.

## Where to go next

<div class="iw-next" markdown>
[Limitations <span>What it cannot see, and what to do</span>](limitations.md)
[How it works <span>Why the count is exact</span>](how-it-works.md)
[Fix a race <span>Five fixes, measured the same way</span>](recipes/fix-a-race.md)
[Is this a real problem? <span>What others have found</span>](market-validation.md)
</div>
