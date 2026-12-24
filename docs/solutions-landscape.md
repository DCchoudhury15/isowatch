# How people fix this today

!!! abstract "In short"

    A real fix has existed since 2012: SERIALIZABLE. Most apps do not use it. Teams use workarounds instead, one place at a
    time, and those work only where a developer remembered them. Nothing tells a team when one was forgotten in
    production. That is what IsoWatch is for. Checked in October 2026.

## 1. The real fix: SERIALIZABLE

With SERIALIZABLE, the result is always the same as if the transactions had run one after another. The app must retry
the transactions that the database rejects.

| Approach | How well it works | Why it has not ended the problem |
|---|---|---|
| [SERIALIZABLE in PostgreSQL](https://dl.acm.org/doi/10.14778/2367502.2367523) (2012) | A real fix. Only a little slower than the next level down | Apps must catch error 40001 and retry the whole transaction ([docs](https://www.postgresql.org/docs/current/mvcc-serialization-failure-handling.html)). Most apps do not |
| Databases where it is the default (CockroachDB, Spanner) | A real fix, for apps written for it | See below |
| [TigerBeetle](https://jepsen.io/analyses/tigerbeetle-0.16.11) | A real fix for one kind of data. Strictly serial, tested by Jepsen | Only for ledgers (debits and credits) |

**Some databases moved away from it as the only choice:**

- CockroachDB added READ COMMITTED in 2023, because retry logic is
  ["often infeasible for existing applications"](https://github.com/cockroachdb/cockroach/blob/master/docs/RFCS/20230122_read_committed_isolation.md).
- Spanner added a [weaker level in 2025](https://docs.cloud.google.com/spanner/docs/use-repeatable-read-isolation), for less waiting and fewer
  rejected transactions.

**Its history is not perfect:**

- [Duplicates were found under it in 2015](https://www.bailis.org/papers/feral-sigmod2015.pdf).
- [Jepsen found a real bug in PostgreSQL 12.3](https://jepsen.io/analyses/postgresql-12.3). It has been fixed.
- [AWS RDS MySQL often broke SERIALIZABLE](https://jepsen.io/analyses/mysql-8.0.34) in 2023.

## 2. What teams actually do

| Pattern | Real fix or workaround | What it covers | What it misses |
|---|---|---|---|
| `SELECT ... FOR UPDATE`, advisory locks | Workaround, one place at a time | The rows you lock | Easy to forget in one place in the code. Does not cover rows you did not lock (write skew) |
| Version columns (Rails `lock_version`, JPA `@Version`) | Workaround, for each table | Lost updates on one row | Write skew over several rows |
| Atomic SQL (`balance = balance - 30`) and database constraints | **The strongest workaround** | Any rule the database can check | Many rules cannot be written as a constraint ("someone must stay on call") |
| Idempotency keys ([as Stripe does](https://brandur.org/idempotency-keys)) | Fixes a different problem | The same request sent twice | Two different requests that change the same data |
| Rate limits, firewalls | Not a fix | Slows down many requests | The [single packet attack](https://portswigger.net/research/smashing-the-state-machine) still fits many requests into one moment |
| Reconciliation jobs (they compare totals) | Finds the damage later | Wrong balances | Hours late, and without the cause |

The [Rails docs](https://api.rubyonrails.org/classes/ActiveRecord/Validations/ClassMethods.html) say themselves that their check for unique values can
fail, and that you should add a unique index.

[Fix a race](recipes/fix-a-race.md) shows the first and the third with code and measurements.

## 3. Research that tries to fix it automatically

| Work | Result | Used in industry |
|---|---|---|
| [Proving when READ COMMITTED is safe](https://dl.acm.org/doi/10.14778/3476249.3476268) (VLDB 2021) | The first check with no false positives and no false negatives | Not that we found |
| [Choosing the isolation level for each transaction](https://dl.acm.org/doi/10.1145/3716374) (PODS 2023, Distinguished Paper) | Computes the cheapest safe level for each kind of transaction | Theory. It needs a model of the workload |
| [TxnSails](https://arxiv.org/abs/2502.00991) (VLDB 2025) and [read promotion](https://doi.org/10.14778/3746405.3746412) (VLDB 2025) | Serializable results at a lower cost, up to 4.8 times faster than SERIALIZABLE in PostgreSQL | Research prototypes |
| [Atropos](https://arxiv.org/pdf/2103.05573) (PLDI 2021) | Changes the tables so that a weaker level is safe. It fixed at least half of the anomalies in every test | Research only |
| Offline detectors (see [prior art](prior-art.md)) | Found real bugs | Developers still fix them by hand |
| [Static analysis](https://codeql.github.com/codeql-query-help/java/java-toctou-race-condition/) (CodeQL, Semgrep) | Has rules for races on files | No common rules for a database read followed by a write |

## 4. Where IsoWatch fits

| What IsoWatch does | Closest existing work | Difference |
|---|---|---|
| Detect in production | None for applications | |
| Explain, and suggest a fix | IsoDiff, RaceDB | Both work offline |
| Protect only where needed (`ProtectFrom`) | The PODS 2023 paper, TxnSails | Neither uses evidence from production |
| Check that a fix worked | None found | |

**Its core is a detector.** Every fix on this page depends on knowing where to use it. IsoWatch tells you where.

**It can also use the real fix, only where it is needed.** It runs the transactions that raced at SERIALIZABLE, with retries, and
leaves the others at their normal level. See [Protection](concepts/protection.md).

- PostgreSQL gives the SERIALIZABLE promise only between transactions that all use it. So **every** kind of transaction in a race
  must be raised, not only one. IsoWatch sees all sides of each race, so it knows which ones.
- Code that never raced while IsoWatch was watching can still race. So this is based on evidence. It is not a proof.
- Combining that evidence with the method of the PODS 2023 paper could be a research contribution.

!!! note "What IsoWatch does not claim"

    IsoWatch does not "solve isolation anomalies". SERIALIZABLE does that. IsoWatch **shows you where your chosen level
    costs you data, with proof, and lets you check that a fix worked.**

## Where to go next

<div class="iw-next" markdown>
[Who has built what <span>The research and products behind this page</span>](prior-art.md)
[Fix a race <span>The fixes, with code and results</span>](recipes/fix-a-race.md)
[Protection <span>SERIALIZABLE only where it is needed</span>](concepts/protection.md)
</div>
