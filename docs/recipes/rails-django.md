# Watch a Rails or Django app

!!! abstract "In short"

    Start the proxy next to the database, and change the host and the port in your app. Add a comment with
    the name of the request to your SQL, so an alert tells you where to look. Then fix the race by
    changing one query.

## What changes

```mermaid
flowchart TB
    R["Rails or Django"]:::pg
    P["isowatch-proxy<br/>port 6432"]:::iw
    D[("PostgreSQL 18<br/>port 5432")]:::pg
    L["Alerts in its log,<br/>numbers on /stats"]:::iw
    R -->|"host and port<br/>changed"| P --> D
    P --> L
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

You need PostgreSQL 18 and the `isowatch-proxy` program. See [Install](../install.md#the-proxy).

## 1. Start the proxy

```bash
isowatch-proxy \
  -listen :6432 \
  -upstream localhost:5432 \
  -dsn 'postgres://postgres@localhost:5432/bank' \
  -tables shop_account \
  -keys raw \
  -http localhost:9187
```

- `-tables` takes the names in the database. Django puts the app's name in front: the model `Account` in the
  app `shop` is the table `shop_account`. In Rails it is `accounts`.
- `-dsn` is used once, to read the structure of the tables. A password can come from `PGPASSWORD`.
- `-keys raw` shows real ids in alerts. Without it they are hashed.

The tables must exist before the proxy starts. Run migrations directly on the database first.

## 2. Change the connection

=== "Django"

    ```python title="settings.py"
    DATABASES = {
        "default": {
            "ENGINE": "django.db.backends.postgresql",
            "NAME": "bank",
            "USER": "postgres",
            "PASSWORD": "...",
            "HOST": "localhost",
            "PORT": "6432",  # was 5432
        }
    }
    ```

=== "Rails"

    ```yaml title="config/database.yml"
    production:
      adapter: postgresql
      database: bank
      username: postgres
      password: <%= ENV["DB_PASSWORD"] %>
      host: localhost
      port: 6432  # was 5432
    ```

Nothing else changes. The proxy sends the password on without reading it. To encrypt the connections, see
[TLS](../proxy.md#tls).

## 3. Give the requests a name

Without a name, an alert shows the SQL but not which request ran it. The proxy reads the name from a comment in the SQL.

=== "Django"

    Add this middleware. It puts the name of the URL pattern after each statement:

    ```python title="shop/middleware.py"
    import re

    from django.db import connection


    class NameTransactions:
        """Adds the name of the view to each SQL statement, as a comment."""

        def __init__(self, get_response):
            self.get_response = get_response

        def __call__(self, request):
            def add_name(execute, sql, params, many, context):
                if request.resolver_match:
                    name = re.sub(r"[^\w.:-]", "_", request.resolver_match.view_name)
                    sql = f"{sql} /*isowatch_name='{name}'*/"
                return execute(sql, params, many, context)

            with connection.execute_wrapper(add_name):
                return self.get_response(request)
    ```

    ```python title="settings.py"
    MIDDLEWARE = [
        # ...
        "shop.middleware.NameTransactions",
    ]
    ```

    Do not remove the `re.sub`. It removes characters that could end the comment early.

    If you use OpenTelemetry, you do not need this middleware. One option adds the route and the trace
    id:

    ```python
    from opentelemetry.instrumentation.django import DjangoInstrumentor

    DjangoInstrumentor().instrument(is_sql_commentor_enabled=True)
    ```

=== "Rails"

    Rails 7 and newer can add the comment without extra code:

    ```ruby title="config/environments/production.rb"
    config.active_record.query_log_tags_enabled = true
    ```

    The default tags contain the controller and the action. The proxy joins them: `accounts#deposit`. It reads
    both formats that Rails can write, `key='value'` and `key:value`.

    When this is on, Rails turns prepared statements off. The
    [Rails guide](https://guides.rubyonrails.org/configuring.html#config-active-record-query-log-tags-enabled)
    says so. Measure your app if that matters to you.

The proxy does **not** use `application_name` for names. [Names and traces](../proxy.md#names-and-traces) lists every tag it reads.

## 4. See the race

This is the typical code: read, change, save.

=== "Django"

    ```python title="shop/views.py"
    @transaction.atomic
    def deposit(request, pk):
        account = Account.objects.get(pk=pk)
        account.balance += 50
        account.save()
        return HttpResponse("ok")
    ```

=== "Rails"

    ```ruby title="app/controllers/accounts_controller.rb"
    def deposit
      Account.transaction do
        account = Account.find(params[:id])
        account.update!(balance: account.balance + 50)
      end
      head :ok
    end
    ```

Send 200 requests, 20 at a time:

```bash
seq 200 | xargs -P 20 -I{} curl -s -o /dev/null http://localhost:8000/deposit/1
```

With the Django app, all 200 answers were `200 OK`. The balance was 900. It should be 10,000. The proxy logged this
(shortened, one alert of 198):

```text
level=WARN msg="isolation anomaly" kind=lost-update unexpected=false
  summary="Lost update on public.shop_account(1): a transaction wrote this row based on an old read
           and replaced 1 newer version(s) it never saw."
  fix="Lock the rows when you read them: add FOR UPDATE to \"SELECT ... FROM \"shop_account\" WHERE ..."
  names=deposit,deposit
```

And it counted the lost writes:

```bash
curl -s localhost:9187/stats
```

```text
{"capture":{"Committed":1005, ... },"lost_writes":182, ... }
```

900 is 18 deposits of 50. So 182 of 200 are lost, and the proxy counted 182.

!!! warning "Code without a transaction needs one more step"

    Without `@transaction.atomic`, the read and the write are two transactions. The race is the same, and
    the balance was 3,950. But by default each transaction is checked alone, and the proxy reported
    **nothing**.

    To find these, start the proxy with `-group-by trace` and send a trace id with each request. The option of
    OpenTelemetry above does it. In our run the balance was then 4,400, with 140 alerts and 112 lost
    writes, which is again exactly the number of deposits that were missing. In Rails, add a tag called
    `traceparent` to `config.active_record.query_log_tags`.

## 5. Fix it

=== "Django"

    **Let the database add.** The best fix when it fits:

    ```python
    from django.db.models import F

    def deposit(request, pk):
        Account.objects.filter(pk=pk).update(balance=F("balance") + 50)
        return HttpResponse("ok")
    ```

    **Or lock the row when you read it.** `select_for_update()` must be inside a transaction:

    ```python
    @transaction.atomic
    def deposit(request, pk):
        account = Account.objects.select_for_update().get(pk=pk)
        account.balance += 50
        account.save()
        return HttpResponse("ok")
    ```

    | 200 deposits of 50, 20 at a time | Balance | Alerts |
    |---|---|---|
    | read, change, save | <mark>900</mark> | 198 |
    | `F("balance") + 50` | 10,000 | 0 |
    | `select_for_update()` | 10,000 | 0 |

=== "Rails"

    **Let the database add.** The best fix when it fits:

    ```ruby
    Account.where(id: params[:id]).update_all(["balance = balance + ?", 50])
    ```

    `update_all` runs no callbacks and no validations, and does not change `updated_at`.

    **Or lock the row when you read it.** `with_lock` starts a transaction and reads the row again with
    `FOR UPDATE`:

    ```ruby
    account = Account.find(params[:id])
    account.with_lock do
      account.update!(balance: account.balance + 50)
    end
    ```

    Do the calculation **inside** the block. Before it, `account.balance` can be old.

For bookings and counts you need another fix. See [Fix a race](fix-a-race.md). The SQL there is the same for
every language.

## What was tested

- **Django: the whole page.** Django 6.1.4 with psycopg 3.3.11, on PostgreSQL 18.6, through the proxy. The proxy followed
  100% of the statements on `shop_account` (1,405 of 1,405). The OpenTelemetry option was tested with
  `opentelemetry-instrumentation-django` 0.67b2.
- **Rails: the SQL, not Rails itself.** We sent SQL in the form that Rails writes through the proxy, with both comment formats. The
  races were found and named `accounts#deposit`, and with `FOR UPDATE` 0 of 200 deposits were lost. The Ruby code follows
  the Rails documentation, but was not run.

## Where to go next

<div class="iw-next" markdown>
[Fix a race <span>Counts, bookings, rules over many rows</span>](fix-a-race.md)
[The proxy <span>TLS, PgBouncer, what it cannot do</span>](../proxy.md)
[The collector <span>Several apps, one place for alerts</span>](../collector.md)
[Metrics and alerts <span>Get a message when it happens</span>](../alerts.md)
</div>
