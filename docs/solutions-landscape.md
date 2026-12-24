# How people fix it today

There is a full fix, but many apps do not use it. Most teams fix one place at a time, and can forget a place. We checked this in October 2026.

## The full fix: SERIALIZABLE

At this level, PostgreSQL gives the same result as if all transactions had run one after another. If that is not possible, it refuses one transaction, and the app
must run it again. PostgreSQL has this [since 2012](https://dl.acm.org/doi/10.14778/2367502.2367523).

**Why many apps do not use it:** the app must catch error 40001 and [repeat the whole transaction](https://www.postgresql.org/docs/current/mvcc-serialization-failure-handling.html). Adding
this to an existing app is a lot of work.

Other databases saw the same:

- CockroachDB had only SERIALIZABLE. It added READ COMMITTED in 2023, because repeating is
  ["often infeasible for existing applications"](https://github.com/cockroachdb/cockroach/blob/master/docs/RFCS/20230122_read_committed_isolation.md).
- Google Spanner added a [weaker level](https://docs.cloud.google.com/spanner/docs/use-repeatable-read-isolation) in 2025.

## What teams do instead

| What they do | What it stops | What it misses |
|---|---|---|
| Do the math in SQL (`balance = balance - 30`) | lost updates in this statement | rules over several rows |
| Add a unique index or another rule in the database | every write that breaks the rule | rules that cannot be written this way |
| Lock with `SELECT ... FOR UPDATE` | problems with the locked rows | places where somebody forgot the lock |
| Add a version column (`lock_version` in Rails, `@Version` in Java) | lost updates of one row | write skew |
| Use [idempotency keys](https://brandur.org/idempotency-keys) | the same request sent twice | two different requests |
| Limit the number of requests | very little | requests that arrive in the same millisecond |
| Compare totals every night | nothing, but it finds the damage | the cause |

[Fix the bug](recipes/fix-a-race.md) shows the best ones, with code.

## Where IsoWatch helps

All these fixes have one problem: **you must know where you need them.** IsoWatch shows you the places where data is really lost, and what to change.

It can also use SERIALIZABLE for you, but only for the code that had a problem. This is called [protection](concepts/protection.md).

IsoWatch does not replace these fixes. It cannot prove that your app has no bugs. It reports what really happened.

??? note "Research about automatic fixes"

    | Work | What it does |
    |---|---|
    | [A paper from 2021](https://dl.acm.org/doi/10.14778/3476249.3476268) | proves when READ COMMITTED is safe |
    | [A paper from PODS 2023](https://dl.acm.org/doi/10.1145/3716374) | finds the cheapest safe level for each transaction |
    | [TxnSails](https://arxiv.org/abs/2502.00991) (2025) and [read promotion](https://doi.org/10.14778/3746405.3746412) (2025) | the safety of SERIALIZABLE, but faster |
    | [Atropos](https://arxiv.org/pdf/2103.05573) (2021) | changes the tables so that a weaker level is safe |

    We did not find any of these in normal use at companies.
