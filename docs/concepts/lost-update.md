# Lost updates

!!! abstract "In short"

    Two transactions read the same row, and both write it back. The second one
    works from an old copy, so it wipes out what the first one wrote. PostgreSQL's
    default level allows it and reports nothing.

## The bug

This code is in many apps. It is right when one person uses it, and wrong when two
do.

```sql
SELECT balance FROM accounts WHERE id = 1;       -- 100
-- the app adds 50
UPDATE accounts SET balance = 150 WHERE id = 1;
```

Two requests at the same moment:

<div class="iw-race" markdown>

| Request A, adds 50 | Request B, adds 30 | The row |
|---|---|---|
| reads 100, version 760 | | 100 |
| | reads 100, version 760 | 100 |
| writes 150, makes version 761 | | |
| commits, gets OK | | 150 |
| | writes 130, replaces version 761 | |
| | commits, gets OK | <mark>130, should be 180</mark> |

</div>

If B tries to write before A has committed, PostgreSQL makes B wait for A. That
does not help. B wakes up and writes the 130 it had already worked out.

## How IsoWatch knows

B **read** version 760 and **replaced** version 761. Those numbers come from
PostgreSQL, in the answers to B's own statements. From them, two facts follow:

```mermaid
flowchart LR
    A["Transaction A<br/>wrote 761"]:::a
    B["Transaction B<br/>read 760, replaced 761"]:::b
    A -->|"B replaced A's version<br/>so A came first"| B
    B -->|"B did not see A's write<br/>so B came first"| A
    classDef a fill:#2a2013,stroke:#f3bf73,stroke-width:1.5px,color:#f5f1f8
    classDef b fill:#12242c,stroke:#85cbe8,stroke-width:1.5px,color:#f5f1f8
```

Each came before the other. No order of the two gives this result, so they stepped on
each other. When the whole circle is about one row, IsoWatch calls it
`lost-update`.

## Counting what was lost

An alert says that a write was lost. IsoWatch also counts **how many**.

For each row it starts at the newest version and walks back: this write was based on that
read, which was that version, and so on. The versions on this path are part of the
current value. A version that is not on the path, and that a later writer replaced
without seeing it, is a lost write.

In the tests, 16 workers add 1 to a counter 640 times. The number IsoWatch counts is
the number the database is missing, in every run:

| Run | Lost in the database | Counted by IsoWatch |
|---|---|---|
| 1 | 582 | 582 |
| 2 | 582 | 582 |
| 3 | 594 | 594 |
| 4 | 596 | 596 |
| 5 | 592 | 592 |

[Results](../results.md) has the details and the commands.

## The usual fixes

| Fix | What it looks like | When |
|---|---|---|
| **One relative update** | `SET balance = balance + 50` | The new value can be written in SQL. The simplest fix |
| **Lock when you read** | `SELECT ... FOR UPDATE` | You need the value in your code first |
| **A stricter level, with retries** | REPEATABLE READ or SERIALIZABLE | Many rows are involved, or you cannot find every place |

The alert names the statement to change. [Fix a race](../recipes/fix-a-race.md) goes
through each of these, with code.

!!! tip "Not every lost update is a bug"

    For a "last seen" time, the newest write should win. Tell IsoWatch to
    [ignore](anomalies.md#ignore-what-you-accept) that table or that transaction.
