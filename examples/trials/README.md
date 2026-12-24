# Trials on real apps

Two open source Go apps, run unchanged on PostgreSQL 18 through `isowatch-proxy`, under concurrent requests. These scripts repeat the trials in [Results, section 8](../../docs/results.md#8-real-apps-unchanged-through-the-proxy).

| Script | App | What it shows |
|---|---|---|
| `gitea.sh` | [Gitea](https://about.gitea.com) (xorm, lib/pq) | A real race: stored counters that come out wrong when requests arrive at once, and the alerts IsoWatch raises for them |
| `listmonk.sh` | [Listmonk](https://listmonk.app) (sqlx, lib/pq) | How much of an app's SQL IsoWatch tracks, mostly `WITH` queries |

## What you need

* Docker, `curl`, `python3`, `openssl` and `ss`
* The test database and the proxy, from the repository root:

```bash
make db      # PostgreSQL 18 on port 55432
make proxy   # build/isowatch-proxy
```

## Gitea

```bash
cd examples/trials
./gitea.sh up         # Gitea on http://127.0.0.1:3000, through the proxy
./gitea.sh comments   # 30 comments at once on a new issue
./gitea.sh close      # 30 issues with a new label, then all closed at once
./gitea.sh report     # what the proxy saw
./gitea.sh down
```

`comments` and `close` print the counter Gitea stored next to the real count. A run on 7 December 2026:

```text
issue 1: stored num_comments | real count
4 | 30
label 1: stored num_issues | real | stored num_closed_issues | real
30 | 30 | 6 | 30
```

`report` then showed 692 anomalies logged, 97% of the statements on watched tables tracked, 0 errors and 0 desyncs. The counts differ from run to run, because they depend on timing.

To see that the race is Gitea's own and not the proxy's, run it without the proxy: `./gitea.sh down`, then `DIRECT=1 ./gitea.sh up` and `./gitea.sh comments` again.

## Listmonk

```bash
./listmonk.sh up       # installs Listmonk's tables, then starts the proxy and Listmonk
./listmonk.sh load     # a new list, 40 subscribers at once, admin pages, a campaign
./listmonk.sh report
./listmonk.sh down
```

A run on 7 December 2026: every request answered as usual (`maintenance/stats` is not in this version and gives 404), the new list ended with 39 rows, 4 of them unsubscribed, as the requests asked, and IsoWatch tracked 83% of the statements on watched tables (267 of 320). The rest are mostly reads inside `WITH` queries, which IsoWatch leaves alone on purpose (see [Which SQL it can follow](../../docs/reference/sql.md#with-queries)).

## Settings

| Variable | Default | What it sets |
|---|---|---|
| `WORK` | `$TMPDIR/isowatch-trial-gitea` or `...-listmonk` | Where the app's data, the proxy log and the login token are kept |
| `GITEA_DB`, `LISTMONK_DB` | `gitea`, `listmonk` | The database the app uses (created when missing) |
| `GITEA_IMAGE`, `LISTMONK_IMAGE` | `...:latest` | The app's image. The published trial used Gitea 28.4 and Listmonk 6.2 |
| `PG_CONTAINER`, `PG_PORT`, `PG_PASSWORD` | `isowatch-pg`, `55432`, `postgres` | The database from `make db` |
| `PROXY_BIN` | `build/isowatch-proxy` | The proxy to run |

The scripts make a throwaway admin user with a random password and keep its login token (Gitea) or session cookie (Listmonk) in `WORK`. The proxy finds the tables to watch when it starts, so the apps create their tables before the proxy starts.
