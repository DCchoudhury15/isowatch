# Try it in 5 minutes

You start a small demo bank that has a bug. You send it 200 deposits at once. Most of them
disappear, and IsoWatch counts how many.

## 1. Start the bank

Pick one way.

=== "With Go"

    You need Go 1.26, a C compiler (such as `gcc`) and Docker.

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make db
    cd examples/bank
    go run . serve
    ```

    `make db` starts PostgreSQL 18. The first `go run` takes about a minute.

    Leave it running. Open a second terminal in the same folder.

=== "With Docker only"

    ```bash
    git clone https://github.com/DCchoudhury15/isowatch
    cd isowatch
    make demo-up
    ```

    The first start takes a few minutes.

## 2. Send 200 deposits

The bank reads the balance, adds 1, and saves the result. Many apps do it this way.

=== "With Go"

    ```bash
    go run . load
    ```

=== "With Docker only"

    ```bash
    make demo-load
    ```

You see something like this:

```text
200 deposits of 1 succeeded in 2.162s
  balance should be: 200
  balance is:        17
  deposits lost:     183

doctors still on call: [] (should never be empty)

IsoWatch saw: map[lost-update:199 write-skew:1]
IsoWatch counted lost writes: 183
```

All 200 deposits got "OK", but only 17 are in the account. The bank lost 183, and IsoWatch counted
183. Your numbers will be a little different, but the two counts always match.

The line about doctors is a second bug, called [write skew](concepts/write-skew.md).

??? note "Why 199 alerts for 183 lost deposits?"

    One bad write can clash with several others, and each clash is one alert. So there are often more
    alerts than lost writes.

## 3. Look at an alert

=== "With Go"

    Look at the terminal where the bank runs:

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

    Open [localhost:16686](http://localhost:16686). Pick the service `isowatch` and click
    **Find Traces**. Open any result and look for `isowatch.anomaly`. It holds the SQL and the fix.

In plain words: deposit `2d1e6c52` read the balance. Then deposit `667c2eeb` changed it. Then
`2d1e6c52` saved its own number over that change, without ever seeing it.

## 4. Run the fixed code

The fixed code locks the row when it reads it.

=== "With Go"

    ```bash
    go run . load -safe
    ```

=== "With Docker only"

    ```bash
    make demo-load MODE=-safe
    ```

```text
  balance should be: 200
  balance is:        200
  deposits lost:     0

IsoWatch saw: map[]
IsoWatch counted lost writes: 0
```

Nothing is lost, and there are no alerts.

## 5. Let IsoWatch protect the bad code

This runs the code with the bug again. After the first lost deposit, IsoWatch makes PostgreSQL stricter
for deposits, and repeats the ones that PostgreSQL refuses.

=== "With Go"

    ```bash
    go run . load -auto
    ```

=== "With Docker only"

    ```bash
    make demo-load MODE=-auto
    ```

```text
  balance should be: 200
  balance is:        181
  deposits lost:     19

IsoWatch protected: [auto-deposit auto-leave] (retries: 1044)
```

The first 19 were lost before IsoWatch could react. After that, none was lost. See
[Protect it until you fix it](concepts/protection.md).

## 6. Stop the demo

=== "With Go"

    Press Ctrl+C in the first terminal. Then:

    ```bash
    make -C ../.. db-stop
    ```

=== "With Docker only"

    ```bash
    make demo-down
    ```

This also deletes the demo's data.
