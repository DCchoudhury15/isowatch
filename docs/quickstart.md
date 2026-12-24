# Quickstart

!!! abstract "In short"

    You start a tiny bank with a bug in it, send it 200 deposits at once, and
    watch 183 of them disappear. IsoWatch counts exactly 183. Then you run the
    fixed code, and it stays quiet. This takes about 5 minutes.

Pick one way. The first shows alerts in your terminal. The second also shows
each lost deposit in a tracing tool, [Jaeger](https://www.jaegertracing.io/).

=== "With Go"

    You need Go 1.26 or newer, a C compiler (such as `gcc`), and Docker for the
    database.

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make db                  # PostgreSQL 18 on port 55432

    cd examples/bank
    go run . serve           # the bank, with IsoWatch inside
    ```

    The first build takes about a minute, because it compiles PostgreSQL's own SQL
    parser. Leave it running, and open a second terminal in the same folder.

=== "With Docker only"

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make demo-up             # PostgreSQL 18, Jaeger, the collector and the bank
    ```

    The first run builds the images and takes a few minutes.

## 1. Lose some money

The bank's `/deposit` does what a lot of code does: it reads the balance, adds the
amount, and writes the result back.

=== "With Go"

    ```bash
    go run . load
    ```

=== "With Docker only"

    ```bash
    make demo-load
    ```

```text
200 deposits of 1 succeeded in 2.162s
  balance should be: 200
  balance is:        17
  deposits lost:     183

doctors still on call: [] (should never be empty)

IsoWatch saw: map[lost-update:199 write-skew:1]
IsoWatch counted lost writes: 183
```

All 200 requests got a success answer. The account holds 17. Your numbers will be a
little different, but the two counts of lost deposits always match.

??? note "Why 199 alerts for 183 lost deposits?"

    An alert is one circle between transactions. One stale write can form a circle
    with several others, so there are often more alerts than lost writes. In the
    collector they are grouped: one bug is one issue.

The line about doctors is a second bug, called [write skew](concepts/write-skew.md).
Two doctors both saw that the other one was on call, and both went home.

## 2. Read an alert

=== "With Go"

    Look at the terminal where the bank runs. Each alert looks like this:

    ```text
    ANOMALY lost-update: Lost update on public.accounts(1): a transaction wrote this row
    based on an old read and replaced 1 newer version(s) it never saw.
        deposit (txn 2d1e6c52) in trace 25e4c83a read public.accounts(1) version 1190954: SELECT balance ...
        deposit (txn 667c2eeb) in trace d87cdc08 replaced public.accounts(1) version 1190954: UPDATE accounts ...
        deposit (txn 667c2eeb) in trace d87cdc08 wrote public.accounts(1) version 1190955: UPDATE accounts ...
        deposit (txn 2d1e6c52) in trace 25e4c83a replaced public.accounts(1) version 1190955: UPDATE accounts ...
        fix: Lock the rows when you read them: add FOR UPDATE to "SELECT balance FROM accounts WHERE id = $1". ...
    ```

=== "With Docker only"

    Open [localhost:16686](http://localhost:16686), pick the service `isowatch`
    and click **Find Traces**. Every result is a request with an alert. Inside each
    one is a span called `isowatch.anomaly`, with the SQL, the fix, and links to the
    other requests.

Read it from the top: one deposit read version 1190954. Another deposit replaced
that version with 1190955. Then the first one replaced 1190955, which it had never
read. [What an alert says](concepts/anomalies.md) explains every line.

## 3. Run the fixed code

`/deposit-safe` is the same code with `FOR UPDATE` added to the `SELECT`.

=== "With Go"

    ```bash
    go run . load -safe
    ```

=== "With Docker only"

    ```bash
    make demo-load MODE=-safe
    ```

```text
200 deposits of 1 succeeded in 3.444s
  balance should be: 200
  balance is:        200
  deposits lost:     0

doctors still on call: [bob] (should never be empty)

IsoWatch saw: map[]
IsoWatch counted lost writes: 0
```

Nothing is lost, and IsoWatch says nothing. It took a little longer, because the
deposits now wait for each other.

## 4. Let IsoWatch step in

This runs the buggy code again. This time IsoWatch protects it: after the first
lost deposit it runs the deposits at PostgreSQL's strictest level, SERIALIZABLE,
and retries the ones PostgreSQL rejects.

=== "With Go"

    ```bash
    go run . load -auto
    ```

=== "With Docker only"

    ```bash
    make demo-load MODE=-auto
    ```

```text
200 deposits of 1 succeeded in 3.485s
  balance should be: 200
  balance is:        181
  deposits lost:     19

IsoWatch saw: map[lost-update:20 write-skew:1]
IsoWatch counted lost writes: 19
IsoWatch protected: [auto-deposit auto-leave] (retries: 1044)
```

The first 19 were already on their way. After that, none is lost.
[Protection](concepts/protection.md) explains what this promises and what it costs.

## Stop it

=== "With Go"

    Press Ctrl+C in the bank's terminal, then:

    ```bash
    make -C ../.. db-stop    # stops and removes the test database
    ```

=== "With Docker only"

    ```bash
    make demo-down           # stops everything and removes the demo's data
    ```

## Now your own app

<div class="iw-next" markdown>
[Go apps <span>pgx, database/sql, GORM, sqlx</span>](adopting.md)
[Any other language <span>Change the connection string</span>](proxy.md)
[Your tests <span>Fail when a race really happens</span>](testing.md)
[How it works <span>Read this once, it is short</span>](how-it-works.md)
</div>
