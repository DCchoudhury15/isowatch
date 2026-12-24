# Spans and metrics

!!! abstract "In short"

    IsoWatch uses two kinds of spans. `isowatch.txn` is the record of one transaction, on the way to the
    collector. `isowatch.anomaly` is the alert. The collector also has seven metrics and an
    optional webhook.

```mermaid
flowchart TB
    A["App or proxy"]:::pg
    C["IsoWatch<br/>collector"]:::iw
    T["Tracing tool"]:::pg
    M["Prometheus"]:::pg
    W["Webhook"]:::pg
    A -->|"isowatch.txn"| C
    C -->|"isowatch.anomaly"| T
    C -->|"isowatch_* metrics"| M
    C -->|"JSON message"| W
    classDef iw fill:#241a33,stroke:#bfa3e6,stroke-width:1.5px,color:#f5f1f8
    classDef pg fill:#17111f,stroke:#6f6180,color:#f5f1f8
```

## Spans

### isowatch.txn

One span for each committed transaction that used a watched table. It starts at `BEGIN` and ends at
`COMMIT`. It is a child of the span of your request, if there is one.

| Attribute | Type | Meaning |
|---|---|---|
| `isowatch.schema` | int | version of this format, now `1` |
| `isowatch.txn.id` | string | id of the transaction, 24 hex characters |
| `isowatch.txn.name` | string | the name you gave it, like `deposit`. Empty without a name |
| `isowatch.txn.isolation` | string | `read committed`, `repeatable read` or `serializable` |
| `isowatch.txn.xids` | int list | the transaction ids in PostgreSQL. More than one with savepoints, none if it only read |
| `isowatch.txn.source` | string | the PostgreSQL cluster. Not there when it is not known |
| `isowatch.txn.history` | string | what was read and written, as JSON. See below |

The collector checks these spans and then removes them, so your tracing tool does not store them. Set
`drop_txn_spans: false` to keep them.

The attribute `isowatch.txn.history` of a real deposit:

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
| `w` | rows that were written: old key `ok`, old version `ox`, new key `nk`, new version `nx`. An insert has no old version, a delete has no new one |
| `q` | the SQL, without values |
| `p` | reads by a condition, such as a count. Only there when the transaction has one |
| `s`, `q` inside an entry | the position of the statement in the transaction, and its SQL in the list `q` |

The key is a hash, unless you set `RawKeys` or `-keys raw`. Values of other columns are never in it.

### isowatch.anomaly

The alert. The collector adds it to the trace of the request that completed the race. Its status is
`Error`, with the summary as the message. It has a link to **each** transaction in the race, and each link
carries `isowatch.txn.id`. Its service name is `isowatch`.

**About the issue** (all races from the same bug):

| Attribute | Type | Meaning |
|---|---|---|
| `isowatch.issue.id` | string | stable id, 16 hex characters |
| `isowatch.issue.new` | bool | true on the first span of an issue |
| `isowatch.issue.count` | int | how often it happened so far |
| `isowatch.issue.first_seen` | string | time of the first one, in UTC |
| `isowatch.issue.unreported` | int | how many happened since the last span without a span of their own. Only when above 0 |
| `isowatch.issue.lost_writes` | int | writes lost to this issue so far. Only when above 0 |

With `report: every`, each race gets its own span. It has the same attributes.

**About this race:**

| Attribute | Type | Meaning |
|---|---|---|
| `isowatch.anomaly.kind` | string | `lost-update`, `write-skew`, `G-single`, `G2-item`, `G2`, `G1c` or `G0`. See [The kinds](../concepts/anomalies.md#the-kinds) |
| `isowatch.anomaly.summary` | string | one sentence: what happened |
| `isowatch.anomaly.fix` | string | what to change, with your SQL |
| `isowatch.anomaly.names` | string list | the names of the transactions. Only when there are any |
| `isowatch.anomaly.traces` | string list | the trace ids of the requests |
| `isowatch.anomaly.steps` | string | what each transaction did, as a JSON list: `trace`, `txn`, `name`, `action`, `table`, `key`, `xmin`, `sql` |
| `isowatch.anomaly.edges` | string | the circle, as a JSON list: `from_trace`, `to_trace`, `kind`, `table`, `key`, `xmin` |
| `isowatch.anomaly.unexpected` | bool | true if the isolation level should have stopped it |
| `isowatch.anomaly.phantom` | bool | true if a read by a condition missed a row. Not there otherwise |
| `isowatch.anomaly.skipped_versions` | int | for a lost update: how many newer versions were replaced without being seen. Only when above 0 |

An `action` is `read`, `wrote`, `replaced` or `missed`. The `kind` of an edge is `ww`, `wr`, `rw` or `rw-pred`.

??? example "A real alert span, shortened"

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

## Metrics

They are on the metrics page of the collector, by default `http://localhost:8888/metrics`. The proxy and the library
have no metrics page. They have [counters](cli.md#the-http-pages).

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `isowatch_anomalies` | counter | `kind`, `table`, `txn_name` | races found. Every one is counted, also with `report: per_issue` |
| `isowatch_lost_writes` | counter | `table` | writes that were overwritten by a transaction that never saw them. Counted every `evict_interval` |
| `isowatch_transactions` | counter | | transactions received and checked |
| `isowatch_decode_errors` | counter | | `isowatch.txn` spans that could not be read |
| `isowatch_notifications_dropped` | counter | `target`: `webhook` or `protection` | messages that were dropped, because the queue was full |
| `isowatch_issues` | gauge | | issues in memory |
| `isowatch_window_transactions` | gauge | | transactions in the window. With `group_by: trace`: requests |

| Label | Values |
|---|---|
| `kind` | the kind of anomaly |
| `table` | `schema.table`. Several tables are sorted and joined with a comma |
| `txn_name` | the names of the transactions, sorted and joined with a comma. `unnamed` without a name |

After 500 different combinations of labels, new ones are counted with `table` and `txn_name` set to `other`.

[Metrics and alerts](../alerts.md) says which ones to look at first, and has the alert rules.

## The webhook message

The collector sends it as a `POST` with JSON to `webhook.url`, for each new issue. With `webhook.repeat: true`
it also sends the new count, at most once per `issue_interval`. This is a real one, from the demo bank:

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
| `text` | the whole message for people. Slack, Mattermost and Rocket.Chat show this field |
| `event` | `new_issue` or `repeat` |
| `issue.id` | the same id as on the alert spans |
| `issue.tables`, `issue.names` | the tables and transaction names of the bug. `names` is not there without names |
| `issue.statements` | the SQL that makes this issue different from others, in a simple form: lower case, values as `?` |
| `issue.count`, `issue.lost_writes` | how often it happened, and how many writes it lost so far |
| `issue.first_seen`, `issue.last_seen` | with the time zone of the collector |
| `anomaly` | the newest race of this issue: the fields mean the same as on the span. `phantom` is only there when true |

A `repeat` message of the same issue, 5 seconds later. Only `text` and the changed fields are shown:

```json
{
  "text": "IsoWatch issue cf503ce7e34c128b (lost-update on public.accounts in deposit) has happened 200 times since 2026-12-24T05:19:21Z. Lost writes so far: 183. Latest traces: c353cfc09cef7199c562b53ae35a92b8, eb8a27843eb1dfbc819d2c6160f36eec",
  "event": "repeat",
  "issue": {"count": 200, "lost_writes": 183}
}
```

[Webhook](../collector.md#webhook) shows how to turn it on, and what happens when the address is down.

## Where to go next

<div class="iw-next" markdown>
[Metrics and alerts <span>What to do when one fires</span>](../alerts.md)
[What an alert says <span>Every part, explained</span>](../concepts/anomalies.md)
[The collector <span>Turn all of this on</span>](../collector.md)
</div>
