# Write skew

!!! abstract "In short"

    Two transactions check the same rule, and both see that it holds. Then each one
    changes a *different* row. Each change alone is fine. Together they break the
    rule. No write is lost, and PostgreSQL reports nothing, even at REPEATABLE READ.

## The bug

A hospital has a rule: at least one doctor is on call. A doctor who wants to go home
runs this code:

```sql
SELECT id FROM doctors WHERE shift = 1 AND on_call;       -- alice, bob
-- the app sees two doctors, so one may leave
UPDATE doctors SET on_call = false WHERE id = 'alice';
```

Alice and Bob both click "leave" at the same moment:

<div class="iw-race" markdown>

| Request A, Alice leaves | Request B, Bob leaves | On call |
|---|---|---|
| reads alice and bob | | alice, bob |
| | reads alice and bob | alice, bob |
| sets alice to off | | |
| | sets bob to off | |
| commits, gets OK | | bob |
| | commits, gets OK | <mark>nobody</mark> |

</div>

Nothing was overwritten. A changed Alice's row and B changed Bob's row. Neither had to
wait for the other. Both checks were right when they ran, and the rule is broken anyway.

## How IsoWatch knows

Each transaction read **both** rows. So each one read a row that the other one replaced.

```mermaid
flowchart LR
    A["Transaction A<br/>read alice and bob<br/>replaced alice"]:::a
    B["Transaction B<br/>read alice and bob<br/>replaced bob"]:::b
    A -->|"A did not see B's write<br/>so A came first"| B
    B -->|"B did not see A's write<br/>so B came first"| A
    classDef a fill:#2a2013,stroke:#f3bf73,stroke-width:1.5px,color:#f5f1f8
    classDef b fill:#12242c,stroke:#85cbe8,stroke-width:1.5px,color:#f5f1f8
```

If A had really run first, B would have seen that Alice had left. If B had run first, A
would have seen that Bob had left. Neither saw it. So no order of the two gives this
result.

Both links in this circle say "did not see the other's write". That is the difference
from a [lost update](lost-update.md), where one link says "replaced the other's version".

This is the real alert for the race above:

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

The check can also be a `SELECT count(*) ... WHERE on_call`. IsoWatch finds the same bug,
because it [lists the rows that were counted](row-versions.md#statements-that-do-not-return-the-rows-they-read).

## Why REPEATABLE READ does not stop it

REPEATABLE READ rejects a transaction that tries to change a row which somebody else changed
in the meantime. Here nobody does that: the two rows are different. So both transactions
commit.

SERIALIZABLE also watches what each transaction **read**. It sees the circle and rejects
one of the two.

| Isolation level | What happens | IsoWatch says |
|---|---|---|
| READ COMMITTED | both commit, nobody is on call | `write-skew` |
| REPEATABLE READ | both commit, nobody is on call | `write-skew` |
| SERIALIZABLE | PostgreSQL rejects one with error 40001 | nothing, which is right |

## The usual fixes

| Fix | What it looks like | When |
|---|---|---|
| **Lock the rows you check** | `SELECT id FROM doctors WHERE shift = 1 AND on_call FOR UPDATE` | The rule is about rows that already exist. The simplest fix |
| **SERIALIZABLE, with retries** | every transaction that takes part in the rule runs at SERIALIZABLE | The rule covers many rows or tables |
| **Keep the number in one row, with a CHECK** | `on_call int CHECK (on_call >= 1)` in a `shifts` table | You want the database itself to refuse |

**With the lock**, B waits at its `SELECT` until A has committed. Then it gets only `bob` back,
sees that Bob is the last one, and stops.

**With the number in one row**, both doctors run `UPDATE shifts SET on_call = on_call - 1`. The
second one waits for the first. Then PostgreSQL refuses it with error 23514, because the
number would become 0.

!!! warning "A count cannot take the lock"

    PostgreSQL refuses `SELECT count(*) ... FOR UPDATE` with *FOR UPDATE is not allowed with
    aggregate functions*. The alert may still suggest it when your check is a count. Read the
    rows instead (`SELECT id ... FOR UPDATE`) and count them in your code.

!!! note "A lock only covers rows that exist"

    If the rule can be broken by a **new** row, `FOR UPDATE` has nothing to lock. That case is
    a [double booking](phantoms.md#check-then-insert), and it has its own fixes.

[Fix a race](../recipes/fix-a-race.md) goes through the fixes with code.

## Where to go next

<div class="iw-next" markdown>
[Counts and double bookings <span>The same circle, with new rows</span>](phantoms.md)
[What an alert says <span>Every line explained</span>](anomalies.md)
[Protection <span>Let IsoWatch switch the level for you</span>](protection.md)
</div>
