# What it cannot see

IsoWatch can **miss** a problem. It reports only what the numbers from PostgreSQL prove. This page lists what it can miss, and what you can do.

## The most important ones

| It misses | What to do |
|---|---|
| **The first time.** A problem must happen once before IsoWatch can see it | use it in [tests](testing.md) too |
| **Some SQL.** For example `SELECT DISTINCT`, or a read inside a `WITH` query | check the [report](adopting.md#4-check-what-isowatch-can-see), and see [which SQL it can follow](reference/sql.md) |
| **SQL that does not go through IsoWatch** | use the wrapped pool or the proxy everywhere |
| **Requests that read and save without a transaction** | [check whole requests](adopting.md#one-request-two-statements) |
| **Transactions that run longer than 2 minutes** | set a longer [window](concepts/anomalies.md#memory) |
| **Tables that you create later** | restart your app or the proxy |
| **Tables without a primary key, partitioned tables and views** | they cannot be watched |
| **Some new rows,** when another request adds them at the same moment | use a [unique index](recipes/fix-a-race.md#3-add-a-unique-index) where only one row may exist |
| **More than 10,000 rows** read by one transaction | raise `MaxReads` |

## Alerts for code that is safe

An alert means that two requests really clashed. This is not always a bug:

- Maybe the newest value should win, for example for a profile picture.
- Maybe your app uses a lock that PostgreSQL does not know, for example in Redis.

In these cases, [ignore](concepts/anomalies.md#ignore-what-you-accept) the table or the name.

## Limits of protection

- It works only for code with a [name](adopting.md#3-give-each-kind-of-work-a-name), and only after the first alert.
- The proxy does not protect. Only the Go library does.
- On a very busy row, a call can give up after 20 tries. [Raise the number](concepts/protection.md#what-it-costs).

## When a table name means another table { #names-that-change-their-meaning }

If you write `accounts` without a schema, PostgreSQL decides which table you mean. In three rare cases IsoWatch can get it wrong:

- You create a **temporary table** with the same name as a watched table.
- You use **`SET ROLE`** with a role that has its own schema.
- You send a **function that changes `search_path`** through the proxy, together with other statements.

Your SQL can then fail with the error `column ... does not exist`. To avoid this, write the schema (`public.accounts`), or exclude the table with
`ExcludeTables`.

## What it costs

- **Time:** about 20 to 55 microseconds for each transaction in our [tests](results.md#speed).
- **Counts:** if you save a count with `UPDATE ... (SELECT count(*) ...)`, PostgreSQL runs the count twice. With an index this is cheap.
