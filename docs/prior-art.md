# Similar tools

Other tools also look for these bugs. We searched in October 2026 and did not find one that does the same as IsoWatch: find problems that **really happened**, in the
**live traffic** of normal apps. This does not prove that there is none.

IsoWatch does not use a new method to find problems. It uses a known method from research.

## Tools that check apps

| Tool | Year | How it is different |
|---|---|---|
| [ACIDRain](https://www.bailis.org/papers/acidrain-sigmod2017.pdf) | 2017 | reads a saved log of SQL, and reports problems that **could** happen |
| [IsoDiff](http://www.vldb.org/pvldb/vol13/p2773-gan.pdf) | 2020 | the same, for MySQL |
| [ReqRacer](https://dl.acm.org/doi/10.1145/3468264.3468594) | 2021 | reads saved requests |
| [MonkeyDB](https://arxiv.org/pdf/2103.02830) | 2021 | a test database that gives bad answers on purpose |
| [IsoPredict](https://arxiv.org/pdf/2404.04621) | 2024 | predicts problems from a saved run |
| [RaceDB](https://par.nsf.gov/servlets/purl/10617180) | 2025 | finds possible problems and then repeats them to check. For security tests |
| [Augur](https://arxiv.org/abs/2609.05288) | 2026 | predicts problems from a saved run, for SQL. The closest to IsoWatch |

These tools find problems before they happen. IsoWatch finds the ones that happened. Both are useful.

## Tools that check databases

These test if the **database** works correctly, not your app.

| Tool | What it is |
|---|---|
| [Jepsen](https://jepsen.io) and [Elle](https://github.com/jepsen-io/elle) | the best known tests for databases. IsoWatch uses the same names for problems |
| [Cobra](https://www.usenix.org/system/files/osdi20-tan.pdf) | checks while the database runs, but needs extra transactions |
| [Version certificate recovery](https://www.doc.ic.ac.uk/~afd/papers/2024/EuroSys.pdf) | reads the row versions of PostgreSQL. IsoWatch uses this idea for apps |

## Products

| Product | What it does |
|---|---|
| [Datadog Database Monitoring](https://www.datadoghq.com/product/database-monitoring/), [pganalyze](https://pganalyze.com/blog/postgresql-log-monitoring-101-deadlocks-checkpoints-blocked-queries) | show slow SQL and locks, not wrong data |
| [CockroachDB Insights](https://www.cockroachlabs.com/docs/stable/monitor-and-analyze-transaction-contention) | shows problems that the database stopped |
| [Antithesis](https://antithesis.com/) | tests software before a release |

## What is new in IsoWatch

- It reports what really happened, and proves it with row versions.
- It runs all the time, in production.
- It works with normal apps.
- Each alert links to the requests in your tracing tool.

??? note "What we did not check fully"

    - We read only the summary of the Augur paper.
    - Some small projects for smart watches are also called "IsoWatch". They have nothing to do with this one.
