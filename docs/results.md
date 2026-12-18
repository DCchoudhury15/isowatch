# Results

Every number on this page was measured on a laptop (12 cores, Linux) against **PostgreSQL 18.6 in Docker**, with the commands shown, so you can repeat them.

```bash
make db        # PostgreSQL 18 on port 55432
make test-db   # runs everything below
```

## 1. Does it count lost writes correctly?

Test: `TestLostWritesMatchTheMoney` in `capture/integration_test.go`.

16 workers each add 1 to the same counter 40 times (640 increments), using the buggy pattern: read the value, then write value + 1, at READ COMMITTED. Every lost update makes the final value smaller. We compare what the database lost with what IsoWatch counted.

| Run | Increments | Final value | Lost in database | Lost counted by IsoWatch |
|---|---|---|---|---|
| 1 | 640 | 58 | 582 | **582** |
| 2 | 640 | 58 | 582 | **582** |
| 3 | 640 | 46 | 594 | **594** |
| 4 | 640 | 44 | 596 | **596** |
| 5 | 640 | 48 | 592 | **592** |

The same test with `SELECT ... FOR UPDATE` (the fix): 640 increments, final value 640, **0 lost, 0 counted, 0 alerts**, every run.

The same race through `database/sql` (`TestSQLTxLostUpdateCountsExactly` in `capture/sqldriver_test.go`): 16 workers, 40 deposits each, with `db.BeginTx` on a connector wrapped by `mon.WrapConnector`.

| Run | Deposits | Final value | Lost in database | Lost counted by IsoWatch |
|---|---|---|---|---|
| 1 | 640 | 40 | 600 | **600** |
| 2 | 640 | 40 | 600 | **600** |
| 3 | 640 | 38 | 602 | **602** |
| 4 | 640 | 51 | 589 | **589** |
| 5 | 640 | 52 | 588 | **588** |

## 2. Does it raise false alarms?

| Test | What it does | Alerts |
|---|---|---|
| `TestNoFalsePositivesUnderSerializable` | 12 workers make random transfers between 5 accounts at SERIALIZABLE. PostgreSQL guarantees no anomalies, so any alert would be a false alarm | **0** in every run (about 100 commits and 380 rejected by PostgreSQL per run) |
| `TestNoFalseAlarmWithForUpdate` | The lost update interleaving, fixed with `FOR UPDATE` | **0** |
| `TestSerializablePreventsAndStaysQuiet` | The lost update interleaving at SERIALIZABLE. PostgreSQL rejects one transaction (error 40001) | **0** |

These tests found two real bugs during development, both now fixed and covered by unit tests:

* A transaction that updated the same row twice was wrongly treated as overwriting someone else's version (it was its own). This caused false alarms at SERIALIZABLE.
* When transactions arrived out of order, one kind of link was missed.

## 3. Does it catch write skew?

`TestDetectsWriteSkew`: two doctors on call, both leave at once.

| Isolation level | Both commit? | IsoWatch |
|---|---|---|
| READ COMMITTED | yes, nobody is left on call | **write-skew** |
| REPEATABLE READ | yes, nobody is left on call | **write-skew** |
| SERIALIZABLE | no, PostgreSQL rejects one | nothing (correct) |

### Check, then insert (a double booking)

`TestCheckThenInsertUnderLoad`: in each round, 8 transactions want the same room at once. Each one looks for a booking (a `SELECT ... LIMIT 1`, or a `count(*)`), finds none, and inserts one. Every round in which the room was booked twice must be reported, and nothing else.

| Check | Rounds | Booked twice | Reported |
|---|---|---|---|
| `SELECT 1 ... LIMIT 1` | 100 | 99 | **99** |
| `SELECT count(*) ...` | 100 | 100 | **100** |
| `SELECT 1 ... LIMIT 1`, starts spread over 4 ms | 100 | 92 | **89** |
| `SELECT count(*) ...`, starts spread over 4 ms | 100 | 90 | **90** |
| `count(*)` after `pg_advisory_xact_lock(room)` | 100 | 0 | **0** |

Through the proxy, with a `count(*)` check, in 100 rounds of 8: every double-booked round was reported in pgx's default mode (100 of 100), in `exec` mode (100 of 100) and in the simple protocol (100 of 100).

The 3 rounds missed with spread starts are the case in [Limitations](limitations.md#check-then-insert): when one booking commits between the other's check and its insert, the second INSERT's snapshot can no longer prove that its check missed the first booking. No round with one booking was ever reported. (The test in the repo runs 30 rounds of the first two and the locked case.)

## 4. Does protection stop the losses?

Test: `TestProtectionStopsLosses`. The same buggy counter as in section 1 (16 workers, 640 increments), with transactions named `incr` and `ProtectFrom` called on every anomaly. Then the same code runs again for another 640 increments.

| Phase | Increments | Lost | Anomalies | Retries |
|---|---|---|---|---|
| 1: until IsoWatch notices | 640 | 16 (IsoWatch counted 16) | 16 | |
| 2: protected | 640 | **0** | **0** | 933 |

The first losses still happen, because IsoWatch has to see a problem before it can act. After that, nothing is lost. The cost is retries: the 16 workers now take turns on the one hot row.

## 5. The demo, end to end

`examples/bank`, 200 concurrent deposits plus two doctors leaving at once:

| | Deposits lost | Doctors on call | IsoWatch |
|---|---|---|---|
| Buggy endpoints, checked in the app | 183 | none | 199 lost-update alerts, 1 write-skew, 183 lost writes counted |
| Buggy endpoints, through the collector (100 deposits) | 91 | none | 99 lost-update spans, 1 write-skew span |
| Buggy endpoints, everything in Docker (`make demo-up`, 200 deposits) | 182 | none | 198 lost-update and 1 write-skew spans in Jaeger, 182 lost writes counted |
| Fixed endpoints | 0 | one stays | nothing |
| Buggy endpoints with protection (`-auto`) | 18 to 19 | none (the one leave happens before protection) | 20 lost-update alerts, 1 write-skew, then protected, about 800 to 900 retries; all 200 deposits succeed |

There are more alerts than lost writes because each alert is one cycle, and one stale write can form a cycle with several others. In the `-auto` runs every deposit holds the one hot row for 5 ms, 20 at once, so the demo sets `MaxRetries: 100`: with the default 20, 7 to 15 of the 200 protected deposits gave up with error 40001 (`load` now prints why requests failed).

## 6. Speed

**Checker** (`go test -bench . -cpu 1 ./checker/`), one CPU core. The time includes Go's garbage collection:

| Workload | Time per transaction | About |
|---|---|---|
| Every transaction reads and writes the same hot row | 1.7 microseconds | 600,000 per second |
| Transactions spread over 10,000 rows | 2.0 microseconds | 500,000 per second |

**Collector** (`go test -bench . -cpu 1 ./processor/isowatchprocessor/`): batches of 512 `isowatch.txn` spans, each a read and an update spread over 10,000 rows. The time covers decoding each span, checking it and removing the `isowatch.txn` spans: **3.0 microseconds per transaction** on one core, about 330,000 per second. With the default 2 minute window it holds about **930 bytes per transaction**, so 10,000 transactions per second need about 1.1 GB (`TestKeepsLittlePerTransaction`). It was 1.4 KB before the checker stopped keeping each transaction's history string: a row key or statement sliced out of that string kept all of it in memory. The checker now copies the few strings it keeps, shares equal statements, and drops the reads and writes it has already turned into its own records. That costs about 1% more CPU.

**Before and after the December 2026 speed work** (same machine, all cores):

| Case | Before | After |
|---|---|---|
| Collector, per transaction (decode and check) | 8.4 microseconds | 2.7 microseconds |
| Decoding one history attribute (read one row, update it) | 5.5 microseconds | 0.7 microseconds |
| Encoding it in the app | 1.6 microseconds | 0.5 microseconds |
| Timer work (count lost writes, forget old transactions) with 200,000 transactions in the window, per tick | 303 ms | 1.0 ms |
| A hot row read by up to 20,000 transactions per version, per transaction | 30 microseconds | 2.5 microseconds |
| A report that read 5,000 rows and commits after all of them changed | 80 ms | 1.2 ms |
| `SELECT count(*)` over 200,000 rows, tracked (plain: 14 ms) | 118 ms | 15 ms |

**Decoding on other cores.** Only the checker has to take transactions one at a time. So for a big batch the collector now decodes spans on other cores, in chunks of 64, while it checks the chunks already decoded, in their original order. The checker sees exactly what it saw before (`TestDecodeAheadKeepsOrder`). On the same batches, all 12 cores, 5 runs each, alternating old and new: **1.81 to 1.56 microseconds per transaction** (median), about 640,000 per second. On one core nothing changes.

Reads by condition cost the checker nothing when no transaction has them: their indexes live beside the main tables and stay empty, and the records of the main tables kept their size. Measured on one core over 12 alternating runs: transactions spread over 10,000 rows 1.39 microseconds before and after; one hot row 1.27 before, 1.30 after (the summary of each anomaly checks for the new case).

The checker holds one lock while it works, so the timer work is time when no new transaction can be added. The history is still the same JSON: the new encoder writes the same bytes as before, and the decoder falls back to Go's `encoding/json` for anything it does not expect, so old and new apps and collectors work together.

How the checker got faster:

* **Most of its memory holds no pointers.** Each row gets a number the first time it is seen, and a row version is one 64-bit number (row number and xmin). Transactions, nodes and versions are kept in blocks of records that refer to each other by number. Go's garbage collector has to look inside memory that holds pointers, and the window can hold millions of transactions. It does not look inside these blocks, so it has much less to scan.
* **Few allocations.** The blocks never move, so each record keeps its first few readers, edges and versions in arrays of its own. A usual transaction allocates nothing in the checker.
* **Lost writes are recounted with numbers.** The recount works on row and version numbers with buffers kept between calls, instead of building new maps keyed by strings each time.

The new checker was compared with the previous one on 214,848 random transactions (both groupings, out of order arrival, eviction, several clusters, primary key changes, deletes, savepoints): every anomaly, step, lost write count and counter was the same.

**Capture overhead** (`go test -bench . ./capture/`): one transaction that reads one row and updates it, against local Docker PostgreSQL, 3,000 transactions, three runs:

| | Run 1 | Run 2 | Run 3 |
|---|---|---|---|
| Plain pgx | 439 us | 449 us | 446 us |
| With IsoWatch | 496 us | 479 us | 464 us |
| Extra | 57 us | 30 us | 18 us |

So about 20 to 55 microseconds per transaction here. Most of that is the extra columns on each statement and parsing SQL the first time it is seen (plans are cached afterwards). Over a real network the database round trip is larger, so the percentage would be smaller. Measure it in your own setup before using it in production.

**Capture work in the app, without the database** (`go test -bench Record ./capture/`): what IsoWatch does with the hidden columns of each row. Same machine, old and new code alternating, 8 runs each on one CPU, median:

| Case | Before | After |
|---|---|---|
| Read one row and update it (hashed keys, the default) | 3.3 microseconds, 32 allocations | 1.5 microseconds, 11 allocations |
| The same with `RawKeys` | 1.1 microseconds, 17 allocations | 0.8 microseconds, 11 allocations |
| A count over 1,000 rows (its list of rows becomes 1,000 reads) | 1.8 ms, 16,013 allocations | 0.5 ms, 1,040 allocations |
| Reading a list of 1,000 rows (`BenchmarkRowList`) | 0.76 ms with `encoding/json`, 9,005 allocations | 0.03 ms, no allocations |

How: keys are hashed straight from the bytes PostgreSQL sent, a read and an update of the same row hash the key once, the first statements of a transaction are looked up in a small list instead of a map, `Scan` reuses its buffer, and lists of rows are read by a small parser that falls back to `encoding/json` for anything it does not expect. The keys are the same as before (`TestKeysAreUnchanged`), and the parser gives what `encoding/json` gives (`TestRowListMatchesJSON`). Against the database this is lost in the time of the round trips: the benchmark above stays within its run to run noise.

**Statements with values written into the SQL** (`go test -bench PlanWithConstants ./capture/rewrite/`). Drivers that use the simple query protocol or interpolate values themselves send a new SQL text for almost every statement, like `UPDATE accounts SET balance = 17 WHERE id = 42`. A cache by text never finds those, and planning one (parse, rewrite, write the SQL back) takes about 48 microseconds. Now statements that differ only in their constants share one plan of their shape (`UPDATE accounts SET balance = $1 WHERE id = $2`), with each statement's own constants put back:

| Case | Before | After |
|---|---|---|
| Planning a statement with new values | 47.7 microseconds, 163 allocations | 0.95 microseconds, 8 allocations |
| Cutting out a sqlcommenter comment (proxy) | 5.4 microseconds, 29 allocations | 0.4 microseconds, 3 allocations |

Through the proxy (`go test -bench ReadUpdate ./proxy/`), one transaction that reads a row and updates it, the table watched, old and new code alternating, median of 5 runs:

| pgx mode | Before | After |
|---|---|---|
| Simple protocol, one client | 1,193 microseconds | 693 microseconds |
| Simple protocol, 24 clients, per transaction | 77.3 microseconds | 59.5 microseconds |
| Prepared statements (the default), one client | 663 microseconds | 650 microseconds (no change: these never missed the cache) |

Why the shared plan is the right plan: the planner treats a constant and a parameter the same way and never reads a constant's value, except a `LIMIT`. Constants after `LIMIT`, `OFFSET` and `FETCH`, typed values like `DATE '2024-01-01'`, type sizes like `numeric(10, 2)` and `ORDER BY 1` stay part of the shape. A shape is shared only when it is seen a second time, and only after a check: its plan, filled in with the first statement's constants, must have the same fields as the plan made for that statement, and SQL that PostgreSQL's parser reads as the same tree. Plans with reads by condition are never shared, because their condition ids include the constants. `TestSharedPlansMatch` compares the shared plan with a full plan for every statement of two test sets, `FuzzSharedPlan` did the same for about 5 million generated statements, and 12 of 12 deliberate bugs in this code were caught by the tests.

## 7. SQL rewriting is checked on a real server

`TestRewrittenSQLRunsOnPostgres` sends every rewritten statement (selects with aliases, joins, `USING`, `FOR UPDATE`, `ORDER BY`, composite keys, updates with `FROM`, deletes, inserts, upserts, `ON CONFLICT DO NOTHING`) to PostgreSQL 18 and checks that it runs.

## 8. Real apps, unchanged, through the proxy

We ran two open source Go apps on PostgreSQL 18.6 through `isowatch-proxy` with `-watch-all`, without changing a line of them, and sent them concurrent requests (`curl` with `xargs -P`).

| App | Driver | Transactions | Statements tracked | Desyncs | Proxy errors |
|---|---|---|---|---|---|
| Gitea 28.4 | xorm + lib/pq | 7,875 | 98% of 9,446 on watched tables (the rest: `DISTINCT`) | 0 | 0 |
| Listmonk 6.2 | sqlx + lib/pq | 341 | 42% of 816 (the rest: `WITH` queries) | 0 | 0 |

Every request behaved the same as without the proxy.

**A real race in Gitea.** Gitea stores counters in parent rows and recomputes them with a count inside an `UPDATE`:

```sql
UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = $1 AND type IN (...)) WHERE id = $2
```

30 comments posted at once to one issue left `num_comments` at 7, 5, 13 and 6 in four runs, instead of 30. 30 issues closed at once left a label's `num_closed_issues` at 3, 6 and 4. It happens with Gitea connected straight to PostgreSQL too, so the proxy is not the cause. The milestone counters, built the same way, were right every time. How it happens is in [How it works](how-it-works.md#5b-a-count-that-missed-a-row-phantoms).

In that first run IsoWatch saw nothing: the missed comment is a phantom, and IsoWatch only followed row versions. That is why it now records reads by condition (see [How it works](how-it-works.md#5b-a-count-that-missed-a-row-phantoms)). We ran the same Gitea again through the new proxy:

| Load | Stored count | Real count | IsoWatch |
|---|---|---|---|
| 30 comments on a new issue at once | 4 | 30 | 348 alerts, all on `comment` and `issue`, every one a missed comment: 28 `G-single` ("Stale value written to public.issue(...)"), 319 `write-skew` (two counts that each missed the other's comment) and 1 `G2` |
| 30 issues created, then closed, at once | 125 and 120 (right) | 125 and 120 | none |

The proxy reports every cycle it finds; the collector groups them into issues (one per kind of bug). The same statement shape is also found from the pgx library, from `database/sql` (plain and prepared statements) and through the proxy in every pgx query mode (`TestDetectsStaleCount`, `TestSQLStaleCount`, `TestStaleCountThroughProxy`, on a real server).

The closed-issue count of a label is a count over a join (`issue_label JOIN issue`), which IsoWatch now follows too (see [How it works](how-it-works.md#5c-a-count-over-a-join)). Two runs through the proxy, each with a new label:

| Load | `num_issues` stored and real | `num_closed_issues` stored and real | IsoWatch |
|---|---|---|---|
| 30 issues with the label created at once | 30 and 30 | 0 and 0 | none |
| then all 30 closed at once (run 1) | 30 and 30 | **3** and 30 | 382 alerts, all from the label recount: 29 "Stale value written to public.label(...)", 353 write skews (two recounts that each missed the other's close) |
| then all 30 closed at once (run 2) | 30 and 30 | **4** and 30 | 372 alerts: 29 stale value, 342 write skews and 1 `G2-item`; 371 of them say to lock the label row at the start of the transaction |

`TestDetectsStaleJoinCountOnClose` and `TestDetectsStaleJoinCountOnLabel` replay both ways this count goes wrong (issues closed at once, and the label put on issues at once) on a real server; `TestLockedJoinRecountStaysQuiet` checks that locking the label row first fixes the count and gives no alert.

**What the trial showed was missing.** Listmonk writes most of its SQL as `WITH` queries, which were not tracked, so IsoWatch saw only 42% of its statements. IsoWatch now follows `INSERT`, `UPDATE` and `DELETE` inside `WITH`, and `SELECT ... GROUP BY` (see [Limitations](limitations.md#with-queries)). We ran one script against Listmonk 6.2 through the old proxy and then the new one, with a new Listmonk container each time: a new list, 40 subscribers added to it (20 at a time), the admin pages that list and count lists, subscribers, campaigns and templates, the dashboard, an export, a campaign created and edited, and 5 subscribers unsubscribed, blocklisted and deleted.

| Proxy | Statements tracked | Untracked: `WITH` | Untracked: other |
|---|---|---|---|
| Before | 34% (119 of 354) | 214 | 21 |
| After | 79% (271 of 342) | 53 | 18 |

Both runs: 0 anomalies, 0 proxy errors, 0 desyncs, and every request returned the same status in both (all 200, except `maintenance/stats`, a page this version does not have, which gave 404 both times). The database ended with what the requests asked for: 39 subscribers on the new list, 4 of them unsubscribed, and Listmonk's API listed the same 39. The 53 `WITH` statements left read inside the `WITH` query (for example the one that loads each subscriber's lists), which IsoWatch leaves alone on purpose: see [Limitations](limitations.md#with-queries).
