# How IsoWatch works

!!! abstract "In short"

    PostgreSQL gives every version of a row a number. IsoWatch notes which number
    each transaction **read** and which number it **replaced**. When the notes of two
    transactions contradict each other, one of them overwrote something it never
    saw. That is a fact from the database, not a guess.

## One lost deposit, from start to end

Two requests add money to the same account, which holds 100. A adds 50, B adds 30.

```mermaid
%%{init: {"sequence": {"mirrorActors": false, "actorMargin": 50, "width": 150, "messageFontSize": 16, "actorFontSize": 17, "noteFontSize": 15}}}%%
sequenceDiagram
    participant A as Request A
    participant P as PostgreSQL
    participant B as Request B
    A->>P: read the balance
    P-->>A: 100, version 760
    B->>P: read the balance
    P-->>B: 100, version 760
    A->>P: write 150
    P-->>A: replaced 760, now 761
    B->>P: write 130
    P-->>B: replaced 761, now 762
    Note over A,B: B read 760 but replaced 761. A's 50 is gone.
```

The account ends at 130. It should be 180. Both requests got a success answer.

What IsoWatch does while this runs:

<div class="iw-steps" markdown>

1.  **It asks for the numbers.** To each `SELECT` it adds the version of the row, a
    hidden column called `xmin`. To each `UPDATE` it adds a `RETURNING` that gives the
    old and the new version. Your code never sees these extra columns.
    [Row versions](concepts/row-versions.md)

2.  **It keeps a record.** When a transaction commits, IsoWatch has a short note: read
    this row at 760, replaced 761, made 762. If it rolls back, the note is thrown away.

3.  **It puts the transactions in order.** B replaced what A wrote, so B came after A.
    B read the row before A's write, so B came before A. Both cannot be true.
    [Lost updates](concepts/lost-update.md)

4.  **It reports the contradiction.** You get the two requests, the SQL and the fix.
    [What an alert says](concepts/anomalies.md)

5.  **If you want, it protects the code.** From then on, the transactions that raced
    run at SERIALIZABLE and are retried when PostgreSQL asks.
    [Protection](concepts/protection.md)

</div>

## The four bugs it finds

<div class="grid cards" markdown>

-   **[Lost update](concepts/lost-update.md)**

    Two transactions change the same row. The second one works from an old copy and
    wipes out the first.

-   **[Write skew](concepts/write-skew.md)**

    Two transactions each check a rule, then change *different* rows. Each check was
    right. Together they break the rule.

-   **[Stale count](concepts/phantoms.md)**

    A counter is computed with `count(*)` while someone else is adding a row. The count
    misses it, and the wrong number is saved.

-   **[Double booking](concepts/phantoms.md#check-then-insert)**

    Two transactions look for a booking, both find none, and both insert one.

</div>

## Where the checking runs

The part that takes notes is always close to your app. The part that compares them
can be in three places.

```mermaid
flowchart LR
    G["Go app<br/>with the library"]:::iw
    X["App in any<br/>language"]:::pg
    R["IsoWatch proxy"]:::iw
    D[("PostgreSQL 18")]:::pg
    C["IsoWatch collector<br/>compares the records"]:::iw
    T["Alerts, metrics,<br/>your tracing tool"]:::pg
    G --> D
    X --> R --> D
    G -.->|records| C
    R -.->|records| C
    C --> T
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

| Where | Good for |
|---|---|
| **Inside your app** (`capture.NewCheckerSink`) | tests, staging, one small service |
| **Inside the proxy** (its default) | apps in any language, behind one proxy |
| **In the collector** (`capture.NewOTLPSink`, or the proxy with `-sink otlp`) | production, many replicas, many services |

One checker has to see both sides of a race. So with several replicas, let them all
send to [one collector](collector.md).

## Three things to know before you rely on it

- **It sees what happened, not what could happen.** The first lost write is lost.
  IsoWatch tells you about it. To find races before production, use it in
  [tests](testing.md) and load tests.
- **It can miss a race.** It reports only what the version numbers prove. When it is not sure it can add
  its columns safely, it runs your statement exactly as written and does not
  follow it. The [coverage report](adopting.md#4-check-what-isowatch-can-see) lists those
  statements.
- **It needs PostgreSQL 18.** Older versions cannot say which version an `UPDATE`
  replaced.

## Privacy

IsoWatch records versions and keys, never the values in your columns.

- **SQL** is kept without its values: `WHERE id = 42` becomes `WHERE id = $1`.
- **Primary keys** are stored as a short hash, so equal keys still match but the real key
  never leaves your app. If your keys are not sensitive, `KeyMode: capture.RawKeys`
  shows them as they are, which makes alerts easier to read.

## Words used on these pages

| Word | Meaning |
|---|---|
| **transaction** | the statements between `BEGIN` and `COMMIT`. A statement on its own is a transaction too |
| **isolation level** | how much a transaction may notice of the others. READ COMMITTED is PostgreSQL's default, SERIALIZABLE is the strictest |
| **row version** | PostgreSQL never changes a row in place. Each write makes a new version |
| **anomaly** | a result that could not happen if the transactions ran one after another |
| **trace** | the record of one request in a tracing tool such as Jaeger |

More are in the [Glossary](reference/glossary.md). Words with a dotted line explain
themselves when you point at them.
