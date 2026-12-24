# Wrong counts and double bookings

Your code looks for rows. At the same moment, another request adds one. Your code cannot see the new row
yet, so it saves a wrong count or books the same room twice.

## Wrong count

Many apps save a count in another table. Here, each issue stores its number of comments:

```sql
INSERT INTO comment (id, issue_id) VALUES (8, 1);
UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = 1)
WHERE id = 1;
```

Two people comment at the same moment:

| Step { .iw-n } | Request A | Request B | Saved count |
|---|---|---|---|
| 1 | adds comment 8 | | 0 |
| 2 | | adds comment 9 | 0 |
| 3 | counts 1, saves 1, gets OK | | 1 |
| 4 | | counts 1, saves 1, gets OK | <mark>1, should be 2</mark> |

B's count started before A was finished. So B did not see comment 8.

This is a real bug in a real app. Gitea counts comments like this. We posted 30 comments at once, and it
saved 7. [See the test](../results.md#8-real-apps-unchanged-through-the-proxy).

### How to fix a wrong count

| Fix | Example |
|---|---|
| **Add, do not count** | `SET num_comments = num_comments + 1` |
| **Lock the parent row first** | run `SELECT id FROM issue WHERE id = 1 FOR UPDATE` before everything else |
| **SERIALIZABLE, with retries** | PostgreSQL refuses one of the two |

The lock must be its own statement, before the count.

## Double booking

A room can be booked once per day. The code looks first, then books:

```sql
SELECT id FROM booking WHERE room = 7 AND day = '2027-01-04';   -- nothing found
INSERT INTO booking (room, day, who) VALUES (7, '2027-01-04', 'ann');
```

| Step { .iw-n } | Ann's request | Ben's request | Bookings |
|---|---|---|---|
| 1 | looks, finds nothing | | 0 |
| 2 | | looks, finds nothing | 0 |
| 3 | books, gets OK | | 1 |
| 4 | | books, gets OK | <mark>2, should be 1</mark> |

Putting the check and the insert in one statement (`INSERT ... WHERE NOT EXISTS`) does not help. The same
thing can happen.

IsoWatch reports this as `write-skew`, because each request missed the row of the other.

### How to fix a double booking

| Fix | Example | Use it when |
|---|---|---|
| **A unique index** | `CREATE UNIQUE INDEX ON booking (room, day)` | only one such row may exist. This is the best fix |
| **An exclusion constraint** | `EXCLUDE USING gist (room WITH =, during WITH &&)` | bookings are time ranges that must not overlap |
| **Lock a shared row** | `SELECT id FROM room WHERE id = 7 FOR UPDATE` before you look | the rule is more than "only one" |
| **SERIALIZABLE, with retries** | PostgreSQL refuses one of the two | you cannot change the table |

`FOR UPDATE` on the first `SELECT` does nothing here. There is no row to lock yet.

[Fix the bug](../recipes/fix-a-race.md) shows the code.

## How IsoWatch sees a missing row

A row that you did not get has no version number to compare. So IsoWatch uses two other facts from
PostgreSQL:

1. **The new row fits your search.** For example, it is a booking for room 7 on that day.
2. **The other request was not finished when you searched.** PostgreSQL gives this information for every
   statement. It is called a snapshot.

If both are true, you missed that row. If IsoWatch cannot prove both, it reports nothing.

??? note "How it gets the proof for an insert"

    A search that finds nothing returns no rows, so there is nothing to attach a snapshot to. IsoWatch
    remembers the search. When the same transaction inserts into that table, IsoWatch checks the new row
    against the earlier search, and asks for the snapshot at that point.

    This leaves a small gap. If the other booking is saved **between** your search and your insert, IsoWatch
    does not report it. In our test it missed 3 of 92 double bookings this way. A search with `count(*)` does
    not have this gap: it found 90 of 90.

??? note "Counts over two tables"

    A count can also read two tables, for example "closed issues with this label":

    ```sql
    UPDATE label SET num_closed_issues = (
      SELECT count(*) FROM issue_label JOIN issue ON issue_label.issue_id = issue.id
      WHERE issue_label.label_id = 1 AND issue.is_closed = true
    ) WHERE id = 1;
    ```

    If two people close two issues at once, each count misses the other issue. IsoWatch finds this too. The
    fixes are the same: lock the label row first, or add and subtract instead of counting.
    [Which joins it follows](../reference/sql.md#counts-over-two-tables)

## When it is not a bug

IsoWatch does not know **why** you read something. If a request reads a chat and then posts a message, and
another request does the same, you get an alert. If that is fine for you,
[ignore it](anomalies.md#ignore-what-you-accept).
