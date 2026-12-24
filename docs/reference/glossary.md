# Word list

Short meanings of the special words in these pages.

## The problems

| Word | Meaning |
|---|---|
| **Race** | two requests run at the same moment, and the result depends on which one is faster |
| **Lost update** | a request overwrites a change that it never saw. [More](../concepts/lost-update.md) |
| **Lost write** | one change that was overwritten like this |
| **Write skew** | two requests check a rule, then change different rows, and break the rule together. [More](../concepts/write-skew.md) |
| **Wrong count** (stale count) | a count is saved, but it missed a new row. [More](../concepts/phantoms.md#wrong-count) |
| **Double booking** | two requests both find nothing, and both add a row. [More](../concepts/phantoms.md#double-booking) |
| **Phantom** | a new row that your search did not see yet |
| **Anomaly** | the general word for all of these. A result that could not happen if requests ran one after another |

## PostgreSQL

| Word | Meaning |
|---|---|
| **Transaction** | SQL statements that PostgreSQL saves together, from `BEGIN` to `COMMIT` |
| **Commit** | the end of a transaction. Its changes are saved |
| **Rollback** | the end of a transaction. Its changes are thrown away |
| **Isolation level** | how strictly PostgreSQL keeps transactions apart |
| **READ COMMITTED** | the normal level. It allows all the problems above |
| **REPEATABLE READ** | stricter. It stops lost updates, but not write skew |
| **SERIALIZABLE** | the strictest level. It stops all of them, but it can refuse a transaction |
| **Error 40001** | PostgreSQL refused a transaction. Run the whole transaction again |
| **Error 40P01** | a deadlock: two transactions wait for each other. Run it again |
| **Lock** | a transaction holds a row, and others must wait to change it |
| **`FOR UPDATE`** | words at the end of a `SELECT` that lock the rows |
| **Row version** | each time you save a row, PostgreSQL makes a new version of it. [More](../concepts/row-versions.md) |
| **`xmin`** | the hidden column with the number of that version |
| **Snapshot** | the list of transactions that were not finished when your statement started |
| **Primary key** | the column that identifies one row |
| **Unique index** | PostgreSQL refuses a second row with the same values |
| **`search_path`** | where PostgreSQL looks for a table if you do not write its schema |

## IsoWatch

| Word | Meaning |
|---|---|
| **Library** | the Go package `capture` that runs in your app. [More](../adopting.md) |
| **Monitor** | what you get from `capture.New`. In the examples it is called `mon` |
| **Proxy** | the program between your app and PostgreSQL. [More](../proxy.md) |
| **Collector** | the program that checks the records of all your apps. [More](../collector.md) |
| **Checker** | the part that compares the records |
| **Record** | a short note about one transaction: what it read and what it replaced |
| **Sink** | where the records go: to a checker in your app, or to a collector |
| **Watched table** | a table that you told IsoWatch to check |
| **Window** | how long a transaction is remembered. 2 minutes by default |
| **Issue** | all alerts of the same bug, put together |
| **Tracked, untracked** | a statement that IsoWatch can follow, or cannot |
| **Coverage report** | the list of statements that IsoWatch cannot follow. [More](../adopting.md#4-check-what-isowatch-can-see) |
| **Protection** | IsoWatch runs code that had an alert at SERIALIZABLE. [More](../concepts/protection.md) |
| **Desync** | the proxy got an answer it did not expect and closed the connection. It should be 0 |

## Tracing

| Word | Meaning |
|---|---|
| **Trace** | everything that belongs to one request |
| **Trace id** | the number of that request |
| **Span** | one step in a trace |
| **OpenTelemetry** | a standard for traces and metrics |
| **OTLP** | the format OpenTelemetry uses to send data |
| **Sampling** | keeping only some of the traces |
| **Jaeger** | a free tool that shows traces |
| **Webhook** | a web address that gets a message when something happens |
