# Write skew

Two requests check the same rule, and the rule is fine. Then each one changes a **different** row.
Together they break the rule.

## How it happens

A hospital has a rule: at least one doctor must be on call. A doctor who wants to go home runs this
code:

```sql
SELECT id FROM doctors WHERE shift = 1 AND on_call;       -- alice, bob
-- two doctors are on call, so one may leave
UPDATE doctors SET on_call = false WHERE id = 'alice';
```

Alice and Bob both click "leave" at the same moment:

| Step { .iw-n } | Alice's request | Bob's request | On call |
|---|---|---|---|
| 1 | sees alice and bob | | alice, bob |
| 2 | | sees alice and bob | alice, bob |
| 3 | sets alice to off, gets OK | | bob |
| 4 | | sets bob to off, gets OK | <mark>nobody</mark> |

No change was overwritten. Both checks were correct when they ran. But now nobody is on call.

## How IsoWatch sees it

Each request read a row that the other one was changing:

- Alice's request read Bob's row, and Bob's request changed it.
- Bob's request read Alice's row, and Alice's request changed it.

If one of them had run first, the other would have seen the change. Neither did. This is the real
alert:

```text
ANOMALY write-skew: Write skew between txn bae6f782 and txn d73234f7: each one
read data the other was changing, then both wrote.
    leave (txn bae6f782) read public.doctors(alice) version 1192840: SELECT id FROM doctors WHERE shift = $1 AND on_call
    leave (txn d73234f7) replaced public.doctors(alice) version 1192840: UPDATE doctors SET on_call = $2 WHERE id = $1
    leave (txn d73234f7) read public.doctors(bob) version 1192840: SELECT id FROM doctors WHERE shift = $1 AND on_call
    leave (txn bae6f782) replaced public.doctors(bob) version 1192840: UPDATE doctors SET on_call = $2 WHERE id = $1
    fix: Each transaction made its decision from rows the other one was changing.
    Lock the rows when you read them: add FOR UPDATE to "SELECT id FROM doctors
    WHERE shift = $1 AND on_call". Or enforce the rule with a database constraint. ...
```

## Which PostgreSQL settings allow it

PostgreSQL has three isolation levels. An isolation level says how strictly it keeps transactions apart.

| Level | What happens |
|---|---|
| READ COMMITTED (the normal one) | both succeed, nobody is on call |
| REPEATABLE READ | both succeed, nobody is on call |
| SERIALIZABLE | PostgreSQL refuses one of them with error 40001 |

REPEATABLE READ does not help, because the two requests change different rows.

## How to fix it

| Fix | Example | Use it when |
|---|---|---|
| **Lock the rows you check** | `SELECT id FROM doctors WHERE shift = 1 AND on_call FOR UPDATE` | the rule is about rows that already exist. This is the simplest fix |
| **SERIALIZABLE, with retries** | every transaction in the rule uses it | the rule covers many rows or tables |
| **Keep the number in one row** | `on_call int CHECK (on_call >= 1)` in a `shifts` table | you want the database to enforce the rule |

With the lock, Bob's request waits until Alice's is done. Then it sees that Bob is the last one, and stops.

!!! warning "You cannot lock a count"

    PostgreSQL refuses `SELECT count(*) ... FOR UPDATE`. Lock the rows first, in the same transaction, and then
    count them. The alert shows the statement:

    ```text
    fix: ... Lock the rows before "SELECT count(*) FROM doctors WHERE shift = $1 AND on_call" reads them:
    run "SELECT 1 FROM doctors WHERE shift = $1 AND on_call FOR UPDATE" first, in the same transaction
    (PostgreSQL does not accept FOR UPDATE in a query with count). ...
    ```

If a **new** row can break the rule, a lock does not help, because there is no row to lock yet. That is a
[double booking](phantoms.md#double-booking).

[Fix the bug](../recipes/fix-a-race.md) shows the code.
