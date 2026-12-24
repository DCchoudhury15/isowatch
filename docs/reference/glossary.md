# Glossary

!!! abstract "In short"

    Every special word in these pages, in one or two easy sentences, with a link to the page that
    explains it. The words are in five groups. Use the search box to jump to one.

## The bugs

| Word | What it means |
|---|---|
| **Race** | Two transactions run at the same moment, and the result depends on which one is faster |
| **Anomaly** | A result that could not happen if the transactions had run one after another. [What an alert says](../concepts/anomalies.md) |
| **Lost update** | A transaction overwrites a row that it had read earlier, and wipes out a change that somebody made in between. [Lost updates](../concepts/lost-update.md) |
| **Lost write** | One write that was wiped out like that. IsoWatch counts them. [Counting lost writes](../concepts/anomalies.md#counting-lost-writes) |
| **Write skew** | Two transactions check the same rule, then change different rows. Together they break the rule. [Write skew](../concepts/write-skew.md) |
| **Stale count** | A count is saved, but it missed a row that was being added. [A count that missed a row](../concepts/phantoms.md#a-count-that-missed-a-row) |
| **Double booking** | Two transactions look for a row, both find none, and both add one. [Check, then insert](../concepts/phantoms.md#check-then-insert) |
| **Phantom** | A row that fits your condition, but was not there yet when you looked. [Counts and double bookings](../concepts/phantoms.md) |
| **Read skew** | One transaction reads two rows, and somebody changes both in between. It sees one old row and one new one |
| **G-single, G2-item, G2, G1c, G0** | Names from database research for kinds of anomaly. [The kinds](../concepts/anomalies.md#the-kinds) |
| **False alert** | An alert about something that did not happen. [Results](../results.md#2-does-it-raise-false-alarms) shows how this is tested |

## Transactions

| Word | What it means |
|---|---|
| **Transaction** | The statements between `BEGIN` and `COMMIT`. PostgreSQL keeps all of them or none |
| **Autocommit** | A statement without `BEGIN` is a transaction of its own. [One request, two statements](../adopting.md#one-request-two-statements) |
| **Commit** | The end of a transaction that keeps its changes. Others can see them from then on |
| **Rollback** | The end of a transaction that throws its changes away |
| **Savepoint** | A mark inside a transaction. You can go back to it without losing the whole transaction |
| **Isolation level** | How much a transaction may notice of others that run at the same time |
| **READ COMMITTED** | PostgreSQL's default level. Each statement sees what was committed when that statement started |
| **REPEATABLE READ** | The whole transaction sees the data from its first statement. PostgreSQL rejects a write to a row that somebody changed since then |
| **SERIALIZABLE** | The strictest level. The result is always one that the transactions could also give one after another. PostgreSQL rejects a transaction if it must |
| **Error 40001** | PostgreSQL's answer when it rejects a transaction at the two stricter levels. Run the whole transaction again |
| **Error 40P01** | A deadlock: two transactions wait for each other, and PostgreSQL stops one of them. Run it again |
| **Retry** | Running a whole transaction again, from its first read. [What a retry looks like](../concepts/protection.md#what-a-retry-looks-like) |
| **Snapshot** | The note of which transactions were finished when a statement started. It decides which rows the statement sees. [How a missed row is proven](../concepts/phantoms.md#how-isowatch-proves-that-a-row-was-missed) |
| **Lock** | A transaction holds a row, and others that want to change it must wait until it ends |
| **FOR UPDATE** | Words at the end of a `SELECT` that lock the rows it returns. [The usual fixes](../concepts/lost-update.md#the-usual-fixes) |
| **Advisory lock** | A lock on a number that your app chooses, not on a row, such as `pg_advisory_xact_lock(42)` |

## Rows and versions

| Word | What it means |
|---|---|
| **Row version** | PostgreSQL never changes a row in place. Each write makes a new version of it. [Row versions](../concepts/row-versions.md) |
| **xmin** | A hidden column in every row: the id of the transaction that wrote this version |
| **Primary key** | The column or columns that name one row. Every watched table needs one |
| **RETURNING** | The part of a write that gives columns back. PostgreSQL 18 can also return the old row. [What IsoWatch adds](../concepts/row-versions.md#what-isowatch-adds-to-your-sql) |
| **Relative update** | An update that works from the current value in SQL, like `SET balance = balance + 50`. It needs no read before it |
| **Aggregate** | A function that makes one value from many rows, such as `count(*)` or `sum(...)`. [Aggregates](../limitations.md#aggregates) |
| **Read by condition** | A read where a `WHERE` chooses the rows, not their key. [Which ones are followed](../limitations.md#reads-by-condition) |
| **Volatile function** | A function that gives a different answer each time, such as `random()` |
| **WITH query** | A query with a name at the start of a statement: `WITH x AS (...)`. Also called a CTE. [WITH queries](../limitations.md#with-queries) |
| **Unique index** | PostgreSQL refuses a second row with the same values in these columns |
| **Exclusion constraint** | Like a unique index, but for a rule such as "these time ranges must not overlap". [Fix a double booking](../concepts/phantoms.md#fix-a-double-booking) |
| **Row level security** | A PostgreSQL setting that shows different rows of a table to different users |
| **search_path** | The list of schemas where PostgreSQL looks for a table name that has no schema. [Names that change their meaning](../limitations.md#names-that-change-their-meaning) |

## IsoWatch parts

| Word | What it means |
|---|---|
| **Library** | The Go package `capture`. It runs inside your app. [Go apps](../adopting.md) |
| **Monitor** | The value you get from `capture.New`, usually called `mon`. It knows the watched tables and starts your transactions |
| **Proxy** | A program between your app and PostgreSQL. It does the work of the library for apps in any language. [The proxy](../proxy.md) |
| **Collector** | A program that gets the records of all your apps and checks them together. [The collector](../collector.md) |
| **Processor** | The IsoWatch part inside an OpenTelemetry Collector |
| **Watched table** | A table that IsoWatch follows. You choose them |
| **Hidden columns** | The columns that IsoWatch adds to your SQL and takes out of the result. [Row versions](../concepts/row-versions.md#your-code-does-not-see-the-extra-columns) |
| **Record** | The short note about one transaction: what it read, replaced and made. [What is kept](../concepts/row-versions.md#what-is-kept-of-a-transaction) |
| **Sink** | The place where the library sends its records: a checker in your app, or a collector |
| **Checker** | The part that compares the records and finds the circles |
| **Link** | What two transactions have to do with each other: one read, replaced or missed what the other wrote. [Read the steps in pairs](../concepts/anomalies.md#read-the-steps-in-pairs) |
| **Circle** | Links that lead back to where they started. The transactions could not have run in any order. In the code it is called a cycle |
| **Window** | How long a transaction is kept for checking after its commit. 2 minutes by default. [Memory](../concepts/anomalies.md#memory) |
| **Alert** | The report of one circle, with the SQL and a fix. [What an alert says](../concepts/anomalies.md) |
| **Issue** | All alerts of the same bug, put together by the collector. [Issues](../collector.md#issues-one-bug-one-report) |
| **Tracked, untracked** | A tracked statement is followed. An untracked one runs unchanged, and a race in it can be missed |
| **Coverage report** | How many of your statements are tracked, and why the others are not. [Check what IsoWatch can see](../adopting.md#4-check-what-isowatch-can-see) |
| **Transaction name** | The name you give a kind of transaction, like `deposit`. Alerts, ignore rules and protection use it |
| **Protection** | IsoWatch runs the transactions that raced at SERIALIZABLE, and retries them. [Protection](../concepts/protection.md) |
| **Protection store** | A table with the protected names, which all replicas read. [Share protection](../production.md#2-share-protection-across-replicas) |
| **Source** | The name of the PostgreSQL cluster in a record. By default it is the cluster's own system identifier. [Several databases](../production.md#3-several-databases) |
| **Desync** | The proxy lost its place in a conversation and closed the connection. The count should stay 0. [Is it safe](../proxy.md#is-it-safe-to-put-in-front-of-my-database) |

## Tracing

| Word | What it means |
|---|---|
| **Trace** | The record of one request through your services |
| **Span** | One step in a trace, with a start, an end and some details |
| **Attribute** | One detail on a span: a name and a value. [All of ours](spans-and-metrics.md) |
| **Trace id** | The number that all spans of one request share. IsoWatch puts it in the alert, so you can open the request |
| **OpenTelemetry** | The open standard for traces, metrics and logs. Often written OTel |
| **OTLP** | The format in which OpenTelemetry data is sent |
| **OpenTelemetry Collector** | A program that receives, changes and forwards this data. The IsoWatch collector is one with our part built in |
| **Sampling** | Keeping only some of the traces, to save space. IsoWatch needs all of its records. [Send every transaction](../production.md#1-send-every-transaction-even-when-you-sample) |
| **Jaeger** | A free tool that shows traces. The [quickstart](../quickstart.md) uses it |
| **sqlcommenter** | A way to put the trace and the route in a comment in the SQL, so the proxy can read them. [Names and traces](../proxy.md#names-and-traces) |
| **Webhook** | A web address that gets a message when something happens, for example in Slack. [Webhook](../collector.md#webhook) |

## Where to go next

<div class="iw-next" markdown>
[How it works <span>The whole idea on one page</span>](../how-it-works.md)
[What an alert says <span>Every line explained</span>](../concepts/anomalies.md)
[Limitations <span>What IsoWatch cannot see</span>](../limitations.md)
</div>
