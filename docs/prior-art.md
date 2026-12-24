# Who has built what (prior art)

!!! abstract "In short"

    Checking transactions for isolation anomalies is a mature field of research, and IsoWatch claims no new algorithm. What
    we did not find is a tool that finds anomalies that **really happened**, all the time, in the production traffic of
    normal apps. The research was done in October 2026, before any code was written.

## Summary

- **IsoWatch does not claim a new checking algorithm.** It uses the standard model (Adya) and a search for circles, as Elle
  does.
- **Tools that look at applications work offline.** Every one we found reads a captured query log or a test run, and mostly
  reports anomalies that **could** happen. These reports include false positives that a developer has to sort out.
- **Tools that check databases** test the database itself, with a workload made for the test. None of them watches a normal
  application in production.
- **The only checker that works online**, Cobra, needs special extra transactions. Later papers call that impractical for
  production.
- **Database monitoring products** (Datadog, pganalyze, CockroachDB) look at speed and locks, not at correctness.
- **OpenTelemetry has no standard fields** for a transaction id, its start and end, its isolation level, or row versions. So today
  nobody can do this from normal traces.

**What is new in IsoWatch, as far as we found:** it finds anomalies that actually happened, continuously, in the production
traffic of normal applications. It uses exact row versions, and links each alert to the traces of the requests. We did not find
anything else that does this. That is not proof that nothing exists.

## 1. Tools that look at applications

These are the closest to IsoWatch.

| Tool | Published | Input | Real or possible anomalies | Online |
|---|---|---|---|---|
| [ACIDRain / 2AD](https://www.bailis.org/papers/acidrain-sigmod2017.pdf) | SIGMOD 2017 | Database query logs, captured while the app is used | Possible ones | No |
| [IsoDiff](http://www.vldb.org/pvldb/vol13/p2773-gan.pdf) | VLDB 2020 | MySQL query log | Possible ones. Tricks and hints from developers cut the false positives | No |
| [IsoPredict](https://arxiv.org/pdf/2404.04621) ([code](https://github.com/PLaSSticity/IsoPredict-implementation)) | PLDI 2024 | Trace of an app on a key value store | Predicts them | No |
| [Augur](https://arxiv.org/abs/2609.05288) | 2026 | Execution traces of apps with SQL | Predicts them | No |
| [RaceDB](https://par.nsf.gov/servlets/purl/10617180) | IEEE S&P 2025 | App code and queries, replayed through a proxy | Possible ones, then confirmed by replay | No (security testing) |
| [ReqRacer](https://dl.acm.org/doi/10.1145/3468264.3468594) | FSE 2021 | Request traces | Possible ones | No |
| [MonkeyDB](https://arxiv.org/pdf/2103.02830) | OOPSLA 2021 | A test database that behaves weakly on purpose | Testing | No |
| [isolator](https://github.com/palkan/isolator) (Ruby gem) | Open source | Rails hooks | A different problem: side effects inside a transaction | Development only |

- **ACIDRain** found 22 serious bugs in 12 popular shop apps that run more than 2 million websites.
- **IsoDiff:** the paper says that checking a real execution would be possible, and leaves it as future work.
- **IsoPredict and Augur** come from the same research group. Augur (2026) is the newest and the closest to IsoWatch, but it is
  still offline prediction.
- **Locks in app code:** a related study ([Ad hoc transactions, SIGMOD 2022](https://ipads.se.sjtu.edu.cn/_media/publications/concerto-sigmod22.pdf)) found more than
  90 places in 8 popular apps where developers built their own locks. In the SQL, those can look like anomalies even when the
  app is safe.
- **Rates can be measured:** [Quantifying isolation anomalies (VLDB 2009)](http://www.vldb.org/pvldb/vol2/vldb09-185.pdf) showed it, and found that the rates are
  sometimes surprising.

## 2. Tools that check databases

IsoWatch uses their ideas.

| Tool | Published | What IsoWatch takes from it |
|---|---|---|
| [Elle](https://people.ucsc.edu/~palvaro/elle_vldb21.pdf) ([code](https://github.com/jepsen-io/elle)) | VLDB 2021 | The names of the anomalies and the fast search for circles. Elle needs special workloads where versions can be worked out. IsoWatch gets the real versions from PostgreSQL |
| [Cobra](https://www.usenix.org/system/files/osdi20-tan.pdf) | OSDI 2020 | The only online checker, but it needs extra "fence" transactions |
| [Version certificate recovery](https://www.doc.ic.ac.uk/~afd/papers/2024/EuroSys.pdf) | EuroSys 2024, Best Paper | **The most important idea:** read the row versions straight from the database. It was built for PostgreSQL. They use it to test databases. IsoWatch uses it to watch applications |
| [Chronos and Aion](https://arxiv.org/pdf/2504.01477) | 2025 | Aion checks online at about 12,000 transactions per second, for testing databases |
| [PolySI](https://www.vldb.org/pvldb/vol16/p1264-wei.pdf), [Plume](https://dl.acm.org/doi/10.1145/3689742), [AWDIT](https://dl.acm.org/doi/10.1145/3742465), [Vbox](https://arxiv.org/pdf/2503.05163), [Boomslang](https://arxiv.org/pdf/2604.20587) | 2023 to 2026 | Faster or more complete algorithms, all for testing databases |

## 3. Products

| Product | What it does | Why it is different |
|---|---|---|
| [Jepsen](https://github.com/jepsen-io/elle) | Tests databases before a release | Not for watching an application |
| [Antithesis](https://antithesis.com/) | Deterministic testing before a release | Not production |
| [Datadog Database Monitoring](https://www.datadoghq.com/product/database-monitoring/), [pganalyze](https://pganalyze.com/blog/postgresql-log-monitoring-101-deadlocks-checkpoints-blocked-queries) | Slow queries, locks, deadlocks | Speed, not correctness |
| [CockroachDB Insights](https://www.cockroachlabs.com/docs/stable/monitor-and-analyze-transaction-contention) | Shows which transaction was in the way when SERIALIZABLE rejected one | Shows conflicts that were prevented, not anomalies that got through |
| Data observability tools (Monte Carlo, Bigeye, Anomalo) | Find odd patterns in data pipelines | Another meaning of "anomaly" |

## 4. Gaps IsoWatch fills

1. **Real, not predicted.** It reports anomalies that happened, and proves them with row versions.
2. **All the time, in production.** It is not a single analysis.
3. **Exact versions for normal apps.** No special workload and no fence transactions.
4. **Linked to traces.** Each alert names the requests, inside the tracing tools that teams already use.
5. **A possible standard.** IsoWatch defines fields that the
   [database conventions of OpenTelemetry](https://opentelemetry.io/docs/specs/semconv/db/database-spans/) do not have yet. See
   [Spans and metrics](reference/spans-and-metrics.md#spans).

## Caveats

- For some papers, only the abstract was read: Augur, Chronos and Aion, Boomslang.
- "Nothing found" is based on searches on the web and on GitHub in October 2026. Check again before you claim "first" in public.
- A few small GitHub projects that have nothing to do with this one also use the name "IsoWatch" (smartwatch apps). That is
  harmless, but good to know.

## Where to go next

<div class="iw-next" markdown>
[How people fix this today <span>From SERIALIZABLE to workarounds</span>](solutions-landscape.md)
[Is this a real problem? <span>Evidence for and against</span>](market-validation.md)
[How it works <span>What IsoWatch does with row versions</span>](how-it-works.md)
</div>
