# Is this a real problem?

!!! abstract "In short"

    Yes. The default settings of the most used databases allow these bugs, researchers find them wherever they
    look, and they have cost real money. But most apps rarely hit them, and nobody is publicly asking for a
    tool like this. Both sides are on this page. Checked in October 2026.

## Evidence that it is

### Almost every app runs at a level that allows it

- In a survey of database administrators, 86% said that most or all of their transactions run at READ COMMITTED
  (Pavlo 2017, as cited in a [PLDI 2023 paper](https://dl.acm.org/doi/pdf/10.1145/3591243)).
- The default levels do not prevent lost updates or write skew
  ([explanation](https://vladmihalcea.com/race-condition/),
  [PostgreSQL docs](https://www.postgresql.org/docs/current/transaction-iso.html)):

| Database | Default level |
|---|---|
| PostgreSQL, Oracle, SQL Server | READ COMMITTED |
| MySQL | REPEATABLE READ |

### Researchers find these bugs wherever they look

| Study | What it found |
|---|---|
| [ACIDRain](https://www.bailis.org/papers/acidrain-sigmod2017.pdf) | 22 serious bugs in 12 shop apps that run more than 2 million websites |
| [IsoDiff](http://www.vldb.org/pvldb/vol13/p2773-gan.pdf) | anomalies in 7 real apps |
| [Ad hoc transactions](https://ipads.se.sjtu.edu.cn/_media/publications/concerto-sigmod22.pdf) | home made locking in all 8 apps studied |
| [RaceDB](https://par.nsf.gov/servlets/purl/10617180) | 18 new bugs and 7 CVEs in 14 apps |

### They have cost real money

| Who | What happened |
|---|---|
| [Flexcoin](https://vladmihalcea.com/race-condition/), 2014 | 896 bitcoins stolen. Many transfers were sent at once, and all read the same balance. The company [shut down](https://www.welivesecurity.com/2014/03/05/bitcoin-bank-flexcoin-shuts-down-after-attackers-loot-570000-from-hot-wallet/) |
| [Poloniex](http://globaleconomicanalysis.blogspot.com/2014/03/more-bitcoin-exchanges-hacked-flexcoin.html) | lost 12.3% of its assets |
| [Starbucks gift cards](https://www.geekwire.com/2015/security-researcher-exploits-flaw-to-load-starbucks-gift-cards-with-free-money/), 2015 | free money from moving a balance twice at once |
| GitLab, 2023 | accounts could be taken over |
| Instacart | a coupon could be used twice |
| [A shop](https://dev.to/michaelajayi_dev/customers-charged-twice-for-the-same-order-a-race-condition-post-mortem-ojl) | customers were charged twice |

### These races are easier to trigger, and more of them are written

- **Attackers got better at it.** The [single packet attack](https://portswigger.net/research/smashing-the-state-machine) of PortSwigger
  (2023) is built into Burp Suite. It sends 20 to 30 requests inside one millisecond. Race conditions are still
  [under 0.3% of HackerOne reports](https://www.hackerone.com/vulnerability-management/sherrets-race-condition), but interest has grown
  since then.
- **Generated code has more of these mistakes.** CodeRabbit compared [470 pull requests](https://www.theregister.com/2025/12/17/ai_code_bugs/) and
  found 1.75 times more logic errors in generated code. The Stack Overflow blog reports about
  [twice as many concurrency mistakes](https://stackoverflow.blog/2026/01/28/are-bugs-and-incidents-inevitable-with-ai-coding-agents/). We did
  not check their method.

### People pay for tools that check correctness

Antithesis raised a [$105M Series A](https://www.finsmes.com/2025/12/antithesis-raises-105m-in-series-a-funding.html) in December 2025. Stripe and Uber
built their own systems to check money movement.

## Evidence against

1. **Most apps rarely hit it.** It needs many requests on the same rows at the same time.
2. **The damage is often found another way.** Finance teams run jobs that compare totals. These notice a wrong balance, hours later and
   without the cause. What IsoWatch adds is the exact requests, within a second.
3. **It detects, it does not prevent the first one.** An attack is over in milliseconds.
   [Protection](concepts/protection.md) can only stop the ones after it.
4. **Nobody is publicly asking for this tool.** The usual advice is "use FOR UPDATE" or "test with barriers". Most teams do not know
   that they have the bug until it costs money.
5. **Setup takes some work.** You need PostgreSQL 18, a change in how the app connects, and a collector if the app has
   more than one replica.

## Verdict

- **The problem is real, well documented, and expensive when it happens.** The conditions for it are the default almost
  everywhere.
- **As a portfolio and research project: strong.**
- **As a product: demand is not proven yet.** The likely users are teams where one row means money: payments and wallets,
  shops (stock, coupons, gift cards), ticket sales, marketplaces, and games with an economy.

## Cheap ways to learn more

- Ask 5 to 10 engineers at payment or shop companies: "Have you had a double spend, oversell or lost update in production? How did you
  find out, and how long did it take?"
- Publish the demo as a blog post ("Replaying the Flexcoin bug and catching it live") and see how people react.

## Where to go next

<div class="iw-next" markdown>
[How people fix this today <span>And where IsoWatch fits</span>](solutions-landscape.md)
[Who has built what <span>Research and products</span>](prior-art.md)
[Lost updates <span>The bug itself, step by step</span>](concepts/lost-update.md)
</div>
