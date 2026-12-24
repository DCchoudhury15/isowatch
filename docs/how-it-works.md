# How it works

PostgreSQL gives every saved version of a row a number. IsoWatch looks at two of these numbers:

- the version a transaction **read**,
- the version it **replaced** when it saved.

If the two are different, somebody else changed the row in between, and that change was overwritten.

A **transaction** is a group of SQL statements that PostgreSQL saves together, from `BEGIN` to
`COMMIT`. A single statement without `BEGIN` is a transaction too.

## One lost deposit, step by step

An account holds 100. A adds 50 and B adds 30.

```mermaid
%%{init: {"sequence": {"mirrorActors": false, "actorMargin": 50, "width": 150, "messageFontSize": 16, "actorFontSize": 17, "noteFontSize": 15}, "themeVariables": {"actorLineColor": "#8a8594"}}}%%
sequenceDiagram
    participant A as Request A
    participant P as PostgreSQL
    participant B as Request B
    A->>P: read the balance
    P-->>A: 100, version 760
    B->>P: read the balance
    P-->>B: 100, version 760
    A->>P: save 150
    P-->>A: replaced 760, now 761
    B->>P: save 130
    P-->>B: replaced 761, now 762
    Note over A,B: B read 760 but replaced 761. A's 50 is gone.
```

B read version 760 but replaced version 761. So B never saw what A saved.

## What IsoWatch does

1. **It asks for the version numbers.** It adds a few columns to your SQL and removes them from the
   result. Your code does not see them. [See the SQL](concepts/row-versions.md)
2. **It writes a short record when a transaction commits.** For example: read version 760, replaced
   version 761. If the transaction is rolled back, there is no record.
3. **It compares the records.** It looks for transactions that overwrote or missed each other's
   changes.
4. **It sends an alert** with the requests, the SQL and a fix. [Read the alert](concepts/anomalies.md)
5. **It can protect the code,** if you turn that on. [Protection](concepts/protection.md)

## The parts of IsoWatch

| Part | What it does |
|---|---|
| **Library** | runs inside a Go app and writes the records |
| **Proxy** | does the same for any other language. It sits between your app and PostgreSQL |
| **Checker** | compares the records and finds the problems |
| **Collector** | a separate program with one checker for many apps |

The checker can run in three places:

| Where | Good for |
|---|---|
| in your Go app | tests, or one small service |
| in the proxy | one app in any language |
| in the [collector](collector.md) | production, with several servers or services |

One checker must see both requests. So if your app runs on several servers, send all records to one
collector.

## What to know before you use it

- **The first loss still happens.** IsoWatch sees what happened, not what could happen. To find
  problems before production, use it in [tests](testing.md).
- **It can miss a problem.** If it is not sure that it can change a statement safely, it leaves it alone.
  A [report](adopting.md#4-check-what-isowatch-can-see) shows you which statements those are.
- **It needs PostgreSQL 18.** Older versions do not say which version a write replaced.

## Your data stays private

IsoWatch does not store the values in your tables.

- **SQL** is kept without values. `WHERE id = 42` becomes `WHERE id = $1`.
- **Primary keys** are stored as a short code (a hash), not as the real key. To see real keys in alerts,
  set `KeyMode: capture.RawKeys`.
