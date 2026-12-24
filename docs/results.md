# Test results

What we tested, and what came out. This page also shows what IsoWatch missed.

We ran everything on one laptop with 12 cores and PostgreSQL 18.6. You can repeat it:

```bash
make db        # starts PostgreSQL 18
make test-db   # runs all tests
```

## The answers

| Question | Answer |
|---|---|
| Is the number of lost writes correct? | Yes, exactly, in 10 of 10 runs |
| Are there false alerts? | None in our tests |
| Does it find write skew? | Yes |
| Does it find double bookings? | Almost all: 378 of 381 |
| Does protection stop the losses? | Yes, after the first ones |
| Does it make the app slower? | A little: 18 to 57 microseconds for each transaction |
| Does it work with real apps? | Yes. It found a real bug in Gitea |

## 1. Is the number of lost writes correct?

16 workers add 1 to the same number, 40 times each. That is 640 additions. The code reads the number and saves the new one, without a lock. We compare what
is really missing with what IsoWatch counted.

| Run | Final number | Really lost | IsoWatch counted |
|---|---|---|---|
| 1 | 58 | 582 | **582** |
| 2 | 58 | 582 | **582** |
| 3 | 46 | 594 | **594** |
| 4 | 44 | 596 | **596** |
| 5 | 48 | 592 | **592** |

This is with pgx. Five more runs with `database/sql` were also exact, with 588 to 602 lost. With `FOR UPDATE`, nothing was lost, and IsoWatch counted 0.

Tests: `TestLostWritesMatchTheMoney`, `TestSQLTxLostUpdateCountsExactly`.

## 2. Are there false alerts?

We ran code that is correct. Here, every alert would be wrong.

| Code | Alerts |
|---|---|
| random transfers at SERIALIZABLE, 12 workers | **0** |
| a deposit with `FOR UPDATE` | **0** |
| a deposit at SERIALIZABLE | **0** |

Tests: `TestNoFalsePositivesUnderSerializable`, `TestNoFalseAlarmWithForUpdate`, `TestSerializablePreventsAndStaysQuiet`.

## 3. Does it find write skew?

Two doctors are on call, and both leave at the same moment.

| Isolation level | What happened | IsoWatch |
|---|---|---|
| READ COMMITTED | nobody is left | **reports write skew** |
| REPEATABLE READ | nobody is left | **reports write skew** |
| SERIALIZABLE | PostgreSQL refuses one | reports nothing, which is correct |

Test: `TestDetectsWriteSkew`.

### Double bookings

8 requests want the same room at the same moment. Each one looks for a booking, finds none, and adds one. We did this 100 times for each line.

| How the code looks for a booking | Booked twice | IsoWatch found |
|---|---|---|
| `SELECT 1 ... LIMIT 1` | 99 | **99** |
| `SELECT count(*)` | 100 | **100** |
| `SELECT 1 ... LIMIT 1`, starting up to 4 ms apart | 92 | **89** |
| `SELECT count(*)`, starting up to 4 ms apart | 90 | **90** |
| `SELECT count(*)`, with a lock | 0 | **0** |

IsoWatch missed 3. This happens when one booking is saved just between the search and the insert of the other request.

Test: `TestCheckThenInsertUnderLoad`.

## 4. Does protection stop the losses?

The same test as in 1, with protection.

| | Additions | Lost | Repeats |
|---|---|---|---|
| until IsoWatch sees the problem | 640 | 16 | |
| after that | 640 | **0** | 933 |

This test uses `MaxRetries: 200`. The default is 20. Test: `TestProtectionStopsLosses`.

## 5. The demo

200 deposits, 20 at a time, and two doctors who leave at once.

| Code | Deposits lost | Doctors left | IsoWatch |
|---|---|---|---|
| with the bugs | 183 | 0 | counted 183, and reported the write skew |
| fixed | 0 | 1 | nothing |
| with the bugs, protected after the first alert | 18 to 19 | 0 | protects after the first alert, so later deposits are safe |

There are usually more alerts than lost writes. [Why](concepts/anomalies.md#alerts-and-lost-writes)

## 6. Speed { #speed }

**In your app.** One transaction that reads a row and updates it, with PostgreSQL on the same machine:

| | Run 1 | Run 2 | Run 3 |
|---|---|---|---|
| without IsoWatch | 439 us | 449 us | 446 us |
| with IsoWatch | 496 us | 479 us | 464 us |
| **more** | 57 us | 30 us | 18 us |

1,000 us (microseconds) are 1 millisecond. Measure it in your own app too.

**In the collector:**

| | |
|---|---|
| Speed | 3.0 microseconds for each transaction, about 330,000 per second on one core |
| Memory | about 930 bytes for each transaction in the window |
| Memory at 10,000 transactions per second | about 1.1 GB, with the default window of 2 minutes |

**In the proxy.** One transaction took about 650 microseconds, and about 450 without a proxy.

??? note "How to repeat the speed tests"

    ```bash
    go test -bench . ./capture/
    go test -bench . -cpu 1 ./checker/
    go test -bench . -cpu 1 ./processor/isowatchprocessor/
    go test -bench ReadUpdate ./proxy/
    go test -bench PlanWithConstants ./capture/rewrite/
    ```

??? note "What became faster in December 2026"

    | What | Before | After |
    |---|---|---|
    | collector, one transaction, all cores | 8.4 us | 2.7 us |
    | counting lost writes, with 200,000 transactions in memory | 303 ms | 1.0 ms |
    | one row that is read by up to 20,000 transactions, for each transaction | 30 us | 2.5 us |
    | a report that read 5,000 rows, and all of them changed | 80 ms | 1.2 ms |
    | `SELECT count(*)` over 200,000 rows (14 ms without IsoWatch) | 118 ms | 15 ms |
    | planning a statement that has its values in the SQL text | 47.7 us | 0.95 us |

    We compared the new checker with the old one on 214,848 random transactions. All results were the same.

## 7. Does the changed SQL always work?

A test sends every kind of changed statement to PostgreSQL 18 and checks that it runs. Test: `TestRewrittenSQLRunsOnPostgres`.

The proxy tests compare every byte of every answer with a direct connection.

## 8. Real apps { #8-real-apps-unchanged-through-the-proxy }

We ran two open source apps through the proxy. We did not change their code.

| App | Statements that IsoWatch could follow | Problems with the proxy |
|---|---|---|
| Gitea 28.4 | 98% of 9,446 | 0 |
| Listmonk 6.2 | 79% of 342 | 0 |

The [scripts](../examples/trials/README.md) are in the repository.

### A real bug in Gitea

Gitea saves the number of comments of each issue. It counts them again after each new comment:

```sql
UPDATE issue SET num_comments =
    (SELECT count(*) FROM comment WHERE issue_id = $1 AND type IN (...))
WHERE id = $2
```

When many comments arrive at once, the number is wrong:

| What we did | Correct number | What Gitea saved |
|---|---|---|
| 30 comments at once on one issue, four times | 30 | 7, 5, 13 and 6 |
| 30 issues with the same label closed at once, three times | 30 | 3, 6 and 4 |

It also happens without the proxy, so the proxy is not the cause. [Wrong counts](concepts/phantoms.md#wrong-count) explains the bug.

**At first, IsoWatch did not see it.** It could not follow counts yet. We added that, and ran Gitea again:

| What we did | Saved | Correct | IsoWatch |
|---|---|---|---|
| 30 comments at once | 4 | 30 | 348 alerts, all for this bug |
| 30 issues with the same label closed at once | 3 | 30 | 382 alerts, all for this bug |
| 30 issues created at once, then closed | 125 and 120 | 125 and 120 | no alerts |

### Listmonk

Listmonk uses many `WITH` queries. At first, IsoWatch could follow only 34% of the statements in our script. Now it follows 79%. The rest read data inside a `WITH`
query, and IsoWatch [does not follow those](reference/sql.md#with-queries).

It found no problems in Listmonk.
