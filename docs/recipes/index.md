# Recipes

!!! abstract "In short"

    Each recipe goes from one situation to a result that you can check. The output you see comes from real
    runs on PostgreSQL 18. Pick the line that fits.

## Find your situation

| Your situation | Recipe | Time | What you need |
|---|---|---|---|
| **An alert came in.** You want to change the code | [Fix a race](fix-a-race.md) | 10 minutes | The SQL from the alert. For the test: Go and PostgreSQL 18 |
| **The app is live.** You want to be careful | [Watch first, then protect](watch-then-protect.md) | 10 minutes to read, then days of watching | An app with IsoWatch in it. For protection: the Go library |
| **Your app uses GORM or sqlx** | [Add it to a GORM or sqlx app](gorm-sqlx.md) | 10 minutes | Go 1.26, a C compiler, PostgreSQL 18 |
| **Your app is in Ruby or Python** | [Watch a Rails or Django app](rails-django.md) | 10 minutes | The proxy, PostgreSQL 18 |
| **You want to stop new races** before they are merged | [Fail a pull request that adds a race](ci.md) | 10 minutes | Go tests, GitHub Actions |

## If none fits

- **You only want to see it work.** The [quickstart](../quickstart.md) runs a small bank with a bug.
- **You use pgx directly.** [Add IsoWatch to a Go app](../adopting.md) is the full guide.
- **You use another language**, such as Java or Node. [The proxy](../proxy.md) works with all of them.
- **You do not have PostgreSQL 18.** Your tests can use it while production stays on an older version. See
  [Find races in tests](../testing.md).

## Where to go next

<div class="iw-next" markdown>
[Fix a race <span>Five fixes, with measured results</span>](fix-a-race.md)
[What an alert says <span>Read it line by line</span>](../concepts/anomalies.md)
[Every option <span>The reference</span>](../reference/configuration.md)
</div>
