# Counts and double bookings

!!! abstract "In short"

    A transaction looks for rows with a condition, for example "all bookings for room 7".
    At the same moment another transaction adds such a row. The first one cannot see it,
    and saves a wrong count or books the room twice. IsoWatch proves this with one more
    fact from PostgreSQL: which transactions were not finished when the read ran.

## The row that was not there yet

[Row versions](row-versions.md) show which version of a row you read. They cannot show a
row that you **did not** get. If another transaction is adding a comment right now, your
`count(*)` does not include it, and nothing in your result says so.

The database name for such a missed row is a **phantom**. It causes two common bugs:

- **A stale count.** You count rows and save the number. The number is too low.
- **A double booking.** You look for a row, find none, and add one. So does somebody else.

These pages call this kind of read a **read by condition**: the rows are chosen by a
`WHERE`, not by their key.

## How IsoWatch proves that a row was missed

It needs two facts. Both come from PostgreSQL.

**1. The row fits the condition.** IsoWatch gives each condition a name, made from its SQL
and its values. If any read with the same condition has listed the row, then the row fits.
A transaction that adds a row and counts right after it lists its own new row, and that is
enough.

**2. The writer was not finished when you read.** Every statement runs on a *snapshot*: a
note of which transactions were finished at that moment. PostgreSQL tells it with
`pg_current_snapshot()`, and IsoWatch adds that to the statement.

Here is a real one:

```text
Request A adds comment 8 as transaction 1192866
Request B counts, on the snapshot 1192866:1192866:
```

The middle number says: every transaction from 1192866 on was not finished yet. A is
transaction 1192866. So B could not see comment 8. (After the last colon, PostgreSQL lists
the lower numbers that were still running. Here there were none.)

```mermaid
flowchart TB
    S["B reads with a condition.<br/>A writes a row"]:::pg
    Q1("Did a read with the same<br/>condition list this row?"):::iw
    Q2("Was A unfinished<br/>in B's snapshot?"):::iw
    N["No link.<br/>Nothing is claimed"]:::pg
    Y["B missed A's row.<br/>So B came before A"]:::bad
    S --> Q1
    Q1 -->|yes| Q2
    Q1 -->|no| N
    Q2 -->|yes| Y
    Q2 -->|no| N
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
    classDef bad fill:#2e1216,stroke:#ff6a62,stroke-width:1.5px,color:#f5f1f8
```

If one of the two facts is missing, IsoWatch adds no link. It also adds one only when the
two transactions overlapped in time. So it can miss a race here, but it does not invent one.

A missed row alone is not an alert. There must be a circle: B came before A for one reason,
and after A for another. The three sections below show the usual ones.

## A count that missed a row

Many apps keep a number in a parent row, and count again after each change:

```sql
INSERT INTO comment (id, issue_id) VALUES (8, 1);
UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = 1)
WHERE id = 1;
```

Two people comment on the same issue at the same moment:

<div class="iw-race" markdown>

| Request A, adds 8 | Request B, adds 9 | Saved count |
|---|---|---|
| adds comment 8 | | 0 |
| counts 1, writes 1 | | 0 |
| | adds comment 9 | 0 |
| | counts 1: it cannot see comment 8 | 0 |
| | waits for A, which holds the issue row | 0 |
| commits, gets OK | | 1 |
| | writes the 1 it counted, commits, gets OK | <mark>1, should be 2</mark> |

</div>

B waited for A, but that did not help. The count belongs to B's statement, and that
statement still uses the snapshot from its start.

The circle:

- B's count missed A's comment, so **B came before A**.
- B replaced the issue row that A wrote, so **B came after A**.

The real alert, shortened:

```text
ANOMALY G-single: Stale value written to public.issue(1): txn 49399710 read rows of
public.comment chosen by a condition (for example a count, or a check that finds nothing)
but could not see public.comment(8), which txn 60f686fb was writing at the same time, then
replaced txn 60f686fb's version of public.issue(1), so txn 60f686fb's change to it is lost.
    comment (txn 49399710) missed public.comment(8) version 1192866: UPDATE issue SET num_comments = ...
    comment (txn 60f686fb) wrote public.comment(8) version 1192866: INSERT INTO comment (id, issue_id) VALUES ($1, $2)
    comment (txn 60f686fb) wrote public.issue(1) version 1192866: UPDATE issue SET num_comments = ...
    comment (txn 49399710) replaced public.issue(1) version 1192866: UPDATE issue SET num_comments = ...
```

This is a real bug in a real app. Gitea counts comments this way. We posted 30 comments at
once, four times, and the saved number was 7, 5, 13 and 6.
[Results](../results.md#8-real-apps-unchanged-through-the-proxy) has the details.

### Fix a stale count

| Fix | What it looks like |
|---|---|
| **Lock the parent row first** | `SELECT id FROM issue WHERE id = 1 FOR UPDATE` as the first statement. The next one waits, and then counts on a new snapshot |
| **Do not count, add** | `SET num_comments = num_comments + 1` |
| **SERIALIZABLE, with retries** | PostgreSQL rejects one of the two |

The lock must be a statement of its own, before the count. `FOR UPDATE` on the comments does
not help: there is no row to lock yet.

## A count over a join

Gitea also saves how many closed issues a label has. This count needs two tables:

```sql
UPDATE label SET num_closed_issues = (
  SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id
  WHERE issue_label.label_id = 1 AND issue.is_closed = true
) WHERE id = 1;
```

A closes issue 1 and B closes issue 2. Both issues have the label:

<div class="iw-race" markdown>

| Request A, closes 1 | Request B, closes 2 | Saved count |
|---|---|---|
| closes issue 1 | | 0 |
| counts 1, writes 1 | | 0 |
| | closes issue 2 | 0 |
| | counts 1: it still sees issue 1 as open | 0 |
| commits, gets OK | | 1 |
| | writes the 1 it counted, commits, gets OK | <mark>1, should be 2</mark> |

</div>

Here the missed row is not new. Issue 1 was there all the time, B only saw its old version.
So normal row versions can prove it, if IsoWatch knows that the count **depended** on issue 1.

For that it lists more than the count did:

| Table | What IsoWatch lists | What it can find |
|---|---|---|
| `issue_label` | the rows for this label, as a read by condition | a label that is put on another issue at the same time |
| `issue` | every issue those rows point to, **closed or not** | an issue that is closed or opened at the same time |

B's list has issue 1 at its old version. A replaced that version. The alert says:

```text
ANOMALY G-single: Stale value written to public.label(1): txn cfbea53f read
public.issue(1) before txn 2a9da702 changed it, and in the same statement replaced
txn 2a9da702's version of public.label(1), so txn 2a9da702's change to it is lost.
```

*In the same statement* matters. One `UPDATE` did the count and the write, so the saved
number came from the old read.

The fixes are the same as above: lock the label row at the start of the transaction, or
add and subtract instead of counting. The alert does not tell you to add `FOR UPDATE` to the
count, because a count inside an `UPDATE` cannot take a lock.

In Gitea, 30 labeled issues closed at once left the number at 3 or 4 instead of 30.
Which of the two tables is followed, and what is not, is in
[Limitations](../limitations.md#aggregates-over-a-join).

## Check, then insert

A room may be booked once per day. The app looks first, then books:

=== "Two statements"

    ```sql
    SELECT id FROM booking WHERE room = 7 AND day = '2027-01-04';   -- no rows
    INSERT INTO booking (room, day, who) VALUES (7, '2027-01-04', 'ann');
    ```

=== "One statement"

    ```sql
    INSERT INTO booking (room, day, who)
    SELECT 7, '2027-01-04', 'ann'
    WHERE NOT EXISTS (SELECT 1 FROM booking WHERE room = 7 AND day = '2027-01-04');
    ```

    One statement does not help. The check inside it runs on a snapshot too.

<div class="iw-race" markdown>

| Request A, for Ann | Request B, for Ben | In the table |
|---|---|---|
| looks, finds nothing | | 0 |
| | looks, finds nothing | 0 |
| inserts Ann, commits, gets OK | | 1 |
| | inserts Ben, commits, gets OK | <mark>2, should be 1</mark> |

</div>

Each check missed the other's row. So A came before B, and B came before A. That is
[write skew](write-skew.md), this time with new rows.

### How the insert proves it

A `SELECT` that finds nothing returns no row, so there is no place to put the snapshot. IsoWatch
lets the `INSERT` bring the proof:

```mermaid
%%{init: {"sequence": {"mirrorActors": false, "actorMargin": 50, "width": 150, "messageFontSize": 16, "actorFontSize": 17, "noteFontSize": 15}}}%%
sequenceDiagram
    participant A as Your app
    participant I as IsoWatch
    participant P as PostgreSQL
    A->>I: SELECT ... room 7
    I->>P: SELECT ... room 7
    P-->>A: no rows
    Note over I: remembers the condition
    A->>I: INSERT ... room 7
    I->>P: INSERT, plus the check
    P-->>I: fits the condition, snapshot
    I-->>A: INSERT 0 1
```

1. IsoWatch remembers the last 8 reads by condition of a transaction.
2. When the transaction inserts into the same table, IsoWatch adds the earlier condition to
   the `INSERT`'s `RETURNING`, checked on the **new** row. It also asks for the snapshot.
3. If the new row fits, IsoWatch knows two things: this row is one that the other check should have
   found, and which transactions this insert could not see.

??? note "The SQL that PostgreSQL gets"

    ```sql
    INSERT INTO booking (id, room, day, who) VALUES ($1, $2, $3, $4)
    RETURNING old.xmin::text AS __isowatch_0, old.id::text AS __isowatch_1,
              new.xmin::text AS __isowatch_2, new.id::text AS __isowatch_3,
              CASE WHEN new.room = $5 AND new.day = $6
                   THEN json_build_array(json_build_array(new.xmin::text, new.id::text))::text
                   ELSE '[]' END AS __isowatch_4,
              pg_current_snapshot()::text AS __isowatch_5
    ```

    `$5` and `$6` are the values of the earlier `SELECT`, sent again. The proxy does the same
    through a hidden prepared statement of its own, so your prepared statements are not
    touched.

The snapshot of the `INSERT` is taken a little later than the check. That is safe: a transaction
that is not finished now was not finished before either. But if the other booking **commits
between your check and your insert**, the later snapshot already sees it, and the race is not
reported.

A check with `count(*)` or `SELECT EXISTS (...)` always returns one row. It carries its own
snapshot and does not have this gap.

| Check | Rounds with a double booking | Reported |
|---|---|---|
| `SELECT 1 ... LIMIT 1`, all at once | 99 | 99 |
| `SELECT count(*)`, all at once | 100 | 100 |
| `SELECT 1 ... LIMIT 1`, spread over 4 ms | 92 | 89 |
| `SELECT count(*)`, spread over 4 ms | 90 | 90 |

No round with a single booking was reported.
[Results](../results.md#check-then-insert-a-double-booking) shows how this was measured, and
[Limitations](../limitations.md#check-then-insert) lists which checks are followed.

### Fix a double booking

| Fix | What it looks like | When |
|---|---|---|
| **A unique index** | `CREATE UNIQUE INDEX ON booking (room, day)` | Only one such row may exist. PostgreSQL refuses the second with error 23505 |
| **An exclusion constraint** | `EXCLUDE USING gist (room WITH =, during WITH &&)` | Bookings are time ranges that must not overlap. Needs the extension `btree_gist`. The error is 23P01 |
| **Lock one shared row** | `SELECT id FROM room WHERE id = 7 FOR UPDATE` before the check | The rule is harder than "only one" |
| **SERIALIZABLE, with retries** | PostgreSQL rejects one of the two with error 40001 | You cannot change the table |

`FOR UPDATE` on the check itself does nothing here: there is no row to lock. REPEATABLE READ
does not help either.

!!! note "Not every alert here is a double booking"

    IsoWatch cannot know why you read. If a request reads the messages of a chat and then posts one,
    and another request does the same at that moment, this is reported as write skew too.
    SERIALIZABLE would reject it as well. If you accept it,
    [ignore](anomalies.md#ignore-what-you-accept) that transaction.

## Where to go next

<div class="iw-next" markdown>
[What an alert says <span>Read every line of it</span>](anomalies.md)
[Fix a race <span>The fixes, with code</span>](../recipes/fix-a-race.md)
[Limitations <span>Which conditions are followed</span>](../limitations.md#reads-by-condition)
</div>
