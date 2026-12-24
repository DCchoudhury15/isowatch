# What is IsoWatch?

IsoWatch finds lost data in apps that use PostgreSQL.

Sometimes two requests change the same data at the same moment, and one of the two changes
disappears. PostgreSQL does not call this an error. Both requests get "OK", so nobody notices.

IsoWatch watches your real traffic. When this happens, it tells you which two requests did it, which
SQL they ran, and how to fix the code.

## An example

An account holds 100. Request A adds 50. Request B adds 30 at the same moment.

| Step { .iw-n } | Request A | Request B | Balance |
|---|---|---|---|
| 1 | reads 100 | | 100 |
| 2 | | reads 100 | 100 |
| 3 | saves 150 | | 150 |
| 4 | | saves 130 | <mark>130</mark> |

The balance should be 180. It is 130. The 50 from request A is gone.

This is called a [lost update](concepts/lost-update.md). IsoWatch also finds
[write skew](concepts/write-skew.md) and
[wrong counts and double bookings](concepts/phantoms.md).

## What you get

When it happens, you get an alert like this one:

```text
lost-update on accounts(1)
  deposit A read the row
  deposit B changed the row
  deposit A changed the row, but never saw the change from B
  fix: add FOR UPDATE to "SELECT balance FROM accounts WHERE id = $1"
```

This one is shortened. [Read the alert](concepts/anomalies.md) shows a full one.

## Where to start

1. **[Try it in 5 minutes](quickstart.md).** A small demo bank loses money on your laptop, and
   IsoWatch catches it.
2. **Add it to your app.** Pick the line that fits:

    | Your app | Read this |
    |---|---|
    | Go | [Go apps](adopting.md) |
    | Go with GORM or sqlx | [GORM and sqlx](recipes/gorm-sqlx.md) |
    | Python, Ruby, Java, Node or anything else | [Any other language](proxy.md) |
    | You only want it in your tests | [Go tests](testing.md) |

3. **When you get an alert,** [read it](concepts/anomalies.md), then
   [fix the bug](recipes/fix-a-race.md).

## What you need

You need **PostgreSQL 18 or newer**. Older versions cannot tell IsoWatch which data a write replaced.
If you only use it in tests, only the test database has to be version 18.

IsoWatch can miss a problem. [What it cannot see](limitations.md) lists when.
