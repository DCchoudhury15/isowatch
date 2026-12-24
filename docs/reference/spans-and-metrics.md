# Spans and metrics

What IsoWatch sends, field by field. You need this page if you build your own alerts or dashboards.

| Name | What it is | Who gets it |
|---|---|---|
| [`isowatch.txn`](#isowatchtxn) | the record of one transaction | the collector |
| [`isowatch.anomaly`](#isowatchanomaly) | an alert | your tracing tool |
| [`isowatch_...`](#metrics) | the metrics | Prometheus |
| [a JSON message](#the-webhook-message) | a message about a new issue | Slack or your own address |

A span is one step in a trace. A trace is everything that belongs to one request.

## Spans

### isowatch.anomaly

This is the alert. It is part of the trace of the request, so you find it in your tracing tool. Its status is `Error`, and it links to every
transaction in the problem. The service name is `isowatch`.

About this problem:

| Field | Type | Meaning |
|---|---|---|
| `isowatch.anomaly.kind` | string | the [kind](../concepts/anomalies.md#the-kinds): `lost-update`, `write-skew`, `G-single`, `G2-item`, `G2`, `G1c` or `G0` |
| `isowatch.anomaly.summary` | string | what happened |
| `isowatch.anomaly.fix` | string | what to change |
| `isowatch.anomaly.names` | string list | the names of the transactions, if they have any |
| `isowatch.anomaly.traces` | string list | the trace ids of the requests |
| `isowatch.anomaly.steps` | string | what each transaction did, as JSON |
| `isowatch.anomaly.edges` | string | which transaction came before which, as JSON |
| `isowatch.anomaly.unexpected` | bool | true if the isolation level should have stopped it |
| `isowatch.anomaly.phantom` | bool | true if a new row was missed. Not there otherwise |
| `isowatch.anomaly.skipped_versions` | int | for a lost update: how many newer versions were overwritten |

About the issue, which is all alerts of the same bug:

| Field | Type | Meaning |
|---|---|---|
| `isowatch.issue.id` | string | the id. It stays the same |
| `isowatch.issue.new` | bool | true the first time |
| `isowatch.issue.count` | int | how often it happened so far |
| `isowatch.issue.first_seen` | string | when it happened first, in UTC |
| `isowatch.issue.unreported` | int | how often it happened since the last alert. Only if above 0 |
| `isowatch.issue.lost_writes` | int | lost writes so far. Only if above 0 |

??? note "A real alert span"

    A write skew from the demo bank, as the `debug` exporter of the collector prints it:

    ```text
    Name           : isowatch.anomaly
    Kind           : Internal
    Status code    : Error
    Status message : Write skew between trace 64790f6f and trace cd3a987b: each one read data the other was changing, then both wrote.
    Attributes:
         -> isowatch.issue.id: Str(5461d9ac5e06a213)
         -> isowatch.issue.count: Int(2)
         -> isowatch.issue.first_seen: Str(2026-12-24T05:19:21.725505683Z)
         -> isowatch.issue.new: Bool(false)
         -> isowatch.anomaly.kind: Str(write-skew)
         -> isowatch.anomaly.unexpected: Bool(false)
         -> isowatch.anomaly.summary: Str(Write skew between trace 64790f6f and trace cd3a987b: each one read data the other was changing, then both wrote.)
         -> isowatch.anomaly.fix: Str(Each transaction made its decision from rows the other one was changing. Lock the rows when you read them: add FOR UPDATE to "SELECT id FROM doctors WHERE shift = $1 AND on_call". Or enforce the rule with a database constraint. Or run these transactions at SERIALIZABLE and retry when PostgreSQL returns error 40001.)
         -> isowatch.anomaly.names: Slice(["leave"])
         -> isowatch.anomaly.steps: Str([{"trace":"64790f6fa7ceec85c42332efd6994184","txn":"875d172eb5f9ee0f8296486d","name":"leave","action":"read","table":"public.doctors","key":"alice","xmin":1565273,"sql":"SELECT id FROM doctors WHERE shift = $1 AND on_call"}, ...])
         -> isowatch.anomaly.traces: Slice(["64790f6fa7ceec85c42332efd6994184","cd3a987bf640ea32097efea320eee15a"])
         -> isowatch.anomaly.edges: Str([{"from_trace":"64790f6fa7ceec85c42332efd6994184","to_trace":"cd3a987bf640ea32097efea320eee15a","kind":"rw","table":"public.doctors","key":"alice","xmin":1565273}, ...])
    ```

    `steps` and `edges` are shortened here. In the span they are complete.

### isowatch.txn

This is the record of one transaction. The library and the proxy send it, and the collector reads it. The collector then removes it, so your tracing
tool does not store it. To keep it, set `drop_txn_spans: false`.

| Field | Type | Meaning |
|---|---|---|
| `isowatch.schema` | int | the version of this format, now `1` |
| `isowatch.txn.id` | string | the id of the transaction |
| `isowatch.txn.name` | string | the name you gave it |
| `isowatch.txn.isolation` | string | `read committed`, `repeatable read` or `serializable` |
| `isowatch.txn.xids` | int list | the transaction numbers in PostgreSQL |
| `isowatch.txn.source` | string | the database server, if known |
| `isowatch.txn.history` | string | what was read and saved, as JSON |

??? note "What is in isowatch.txn.history"

    ```json
    {
      "r": [{"t": "public.accounts", "k": "1", "x": 1565067, "s": 0, "q": 0}],
      "w": [{"t": "public.accounts", "ok": "1", "ox": 1565067, "nk": "1", "nx": 1565068, "s": 1, "q": 1}],
      "q": ["SELECT balance FROM accounts WHERE id = $1 ", "UPDATE accounts SET balance = $1 WHERE id = $2"]
    }
    ```

    | Field | Meaning |
    |---|---|
    | `r` | rows that were read: table `t`, key `k`, version `x` |
    | `w` | rows that were saved: old key `ok`, old version `ox`, new key `nk`, new version `nx` |
    | `q` | the SQL, without values |
    | `p` | searches, such as a count. Only if there are any |
    | `s`, `q` inside an entry | the number of the statement, and its place in the list `q` |

    The key is a short code, unless you turned on real keys. Values of other columns are never in it.

## Metrics

The collector shows them at `http://localhost:8888/metrics`. The proxy and the library have [other numbers](cli.md#the-http-pages).

| Metric | Labels | Meaning |
|---|---|---|
| `isowatch_anomalies` | `kind`, `table`, `txn_name` | how many problems were found |
| `isowatch_last_anomaly_timestamp_seconds` | `kind`, `table`, `txn_name` | when the last one of this kind was found, as a Unix time |
| `isowatch_lost_writes` | `table` | how many writes were lost |
| `isowatch_last_lost_write_timestamp_seconds` | `table` | when the last lost write was found, as a Unix time |
| `isowatch_transactions` | | how many transactions were checked |
| `isowatch_decode_errors` | | how many records could not be read |
| `isowatch_notifications_dropped` | `target` | how many messages were lost. `target` is `webhook` or `protection` |
| `isowatch_issues` | | how many issues are remembered now |
| `isowatch_window_transactions` | | how many transactions are remembered now |

`isowatch_issues` and `isowatch_window_transactions` can go down. All others only go up. They start again when the collector restarts.

- If several tables or names are in one problem, they are joined with a comma.
- `txn_name` is `unnamed` if there is no name.
- After 500 different label sets, new ones are counted as `other`.

[Metrics and alerts](../alerts.md) shows which ones to look at first.

## The webhook message

The collector sends this as a `POST` to your [webhook](../collector.md#webhook) address, for each new issue:

```json
{
  "text": "IsoWatch found a new lost-update issue on public.accounts in deposit (issue cf503ce7e34c128b).\nLost update on public.accounts(1): a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.\nFix: Lock the rows when you read them: add FOR UPDATE to \"SELECT balance FROM accounts WHERE id = $1\". Or write it as one relative update (for example SET balance = balance + $1) instead of reading and then writing. Or run these transactions at REPEATABLE READ or SERIALIZABLE and retry when PostgreSQL returns error 40001.\nTraces: f6bade0f207cddf6c944e7abe525a32d, f0f3021c0cc12ab8ef112c40707c2a0b",
  "event": "new_issue",
  "issue": {
    "id": "cf503ce7e34c128b",
    "kind": "lost-update",
    "tables": ["public.accounts"],
    "names": ["deposit"],
    "statements": [
      "select balance from accounts where id = ?",
      "update accounts set balance = ? where id = ?"
    ],
    "first_seen": "2026-12-24T10:49:21.705608225+05:30",
    "last_seen": "2026-12-24T10:49:21.705608225+05:30",
    "count": 1,
    "lost_writes": 0
  },
  "anomaly": {
    "kind": "lost-update",
    "unexpected": false,
    "summary": "Lost update on public.accounts(1): a transaction wrote this row based on an old read and replaced 1 newer version(s) it never saw.",
    "fix": "Lock the rows when you read them: add FOR UPDATE to \"SELECT balance FROM accounts WHERE id = $1\". Or write it as one relative update (for example SET balance = balance + $1) instead of reading and then writing. Or run these transactions at REPEATABLE READ or SERIALIZABLE and retry when PostgreSQL returns error 40001.",
    "traces": ["f6bade0f207cddf6c944e7abe525a32d", "f0f3021c0cc12ab8ef112c40707c2a0b"],
    "names": ["deposit"]
  }
}
```

| Field | Meaning |
|---|---|
| `text` | the whole message. Slack, Mattermost and Rocket.Chat show this |
| `event` | `new_issue` or `repeat` |
| `issue.id` | the same id as in the alert |
| `issue.tables`, `issue.names` | the tables and the names. `names` is not there if there are none |
| `issue.statements` | the SQL that belongs to this issue |
| `issue.count`, `issue.lost_writes` | how often it happened, and how many writes were lost |
| `issue.first_seen`, `issue.last_seen` | the first and the last time |
| `anomaly` | the newest alert, with the same fields as above |

??? note "A repeat message"

    With `webhook.repeat: true` you also get this when the issue happens again. Only the changed fields are shown here:

    ```json
    {
      "text": "IsoWatch issue cf503ce7e34c128b (lost-update on public.accounts in deposit) has happened 200 times since 2026-12-24T05:19:21Z. Lost writes so far: 183. Latest traces: c353cfc09cef7199c562b53ae35a92b8, eb8a27843eb1dfbc819d2c6160f36eec",
      "event": "repeat",
      "issue": {"count": 200, "lost_writes": 183}
    }
    ```
