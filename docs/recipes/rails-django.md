# Rails and Django

You start the [proxy](../proxy.md), change the port in your app, and add a name to your SQL. Then IsoWatch can tell you
which request lost data.

You need PostgreSQL 18 and the proxy. [Install it](../install.md#proxy)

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

- **`-tables`** needs the name in the database. In Django, the model `Account` in the app `shop` is `shop_account`. In Rails it
  is `accounts`.
- **`-keys raw`** shows real ids in alerts. Without it you see a short code.
- Run your migrations before you start the proxy.

## 2. Change the port in your app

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

## 3. Add a name to your SQL

The name tells you which request ran the SQL.

=== "Django"

    Add this middleware. It adds the name of the view as a comment:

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

    Keep the `re.sub`. It removes characters that could end the comment too early.

    If you use OpenTelemetry, you do not need the middleware. This option adds the name and the trace id:

    ```python
    from opentelemetry.instrumentation.django import DjangoInstrumentor

    DjangoInstrumentor().instrument(is_sql_commentor_enabled=True)
    ```

=== "Rails"

    Rails 7 and newer can do it with one setting:

    ```ruby title="config/environments/production.rb"
    config.active_record.query_log_tags_enabled = true
    ```

    The name is then the controller and the action, for example `accounts#deposit`.

    This setting also [turns prepared statements off](https://guides.rubyonrails.org/configuring.html#config-active-record-query-log-tags-enabled)
    in Rails. Check the speed of your app if that matters to you.

## 4. See the bug

This code reads the balance, adds 50, and saves it:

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

In our test with Django, all 200 requests got `200 OK`. The balance should be 10,000. It was 900.

The proxy logged alerts like this one:

```text
level=WARN msg="isolation anomaly" kind=lost-update unexpected=false
  summary="Lost update on public.shop_account(1): a transaction wrote this row based on an old read
           and replaced 1 newer version(s) it never saw."
  fix="Lock the rows when you read them: add FOR UPDATE to \"SELECT ... FROM \"shop_account\" WHERE ..."
  names=deposit,deposit
```

It counted 182 lost writes. That is correct: 182 of the 200 deposits were missing.

!!! warning "If your code has no transaction"

    Without `@transaction.atomic`, the read and the save are separate, and the proxy finds nothing by default.

    Start the proxy with `-group-by trace`, and add the trace id to your SQL. In Django, use the OpenTelemetry option
    above. In Rails, add a tag called `traceparent` to `config.active_record.query_log_tags`.

## 5. Fix it

**Let the database do the adding.** This is the best fix when it fits.

=== "Django"

    ```python
    from django.db.models import F

    def deposit(request, pk):
        Account.objects.filter(pk=pk).update(balance=F("balance") + 50)
        return HttpResponse("ok")
    ```

=== "Rails"

    ```ruby
    Account.where(id: params[:id]).update_all(["balance = balance + ?", 50])
    ```

    `update_all` runs no callbacks and no validations, and it does not change `updated_at`.

**Or lock the row when you read it.**

=== "Django"

    ```python
    @transaction.atomic
    def deposit(request, pk):
        account = Account.objects.select_for_update().get(pk=pk)
        account.balance += 50
        account.save()
        return HttpResponse("ok")
    ```

=== "Rails"

    ```ruby
    account = Account.find(params[:id])
    account.with_lock do
      account.update!(balance: account.balance + 50)
    end
    ```

    Work out the new balance **inside** the block. Before it, `account.balance` can be old.

With both Django fixes, the balance was 10,000 and there were no alerts.

[Fix the bug](fix-a-race.md) shows the fixes for counts and bookings. The SQL is the same in every language.

## What we tested

- **Django:** everything on this page, with Django 6.1.4, psycopg 3.3.11 and PostgreSQL 18.6.
- **Rails:** only the SQL that Rails writes, sent through the proxy. The Ruby code follows the Rails documentation, but we did
  not run it.
