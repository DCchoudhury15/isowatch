# Is this a real problem?

Yes, but most apps do not have it often. This page shows both sides. We checked it in October 2026.

## Why it is real

### The normal settings allow it

| Database | Normal level | Can data be lost? |
|---|---|---|
| PostgreSQL, Oracle, SQL Server | READ COMMITTED | yes |
| MySQL | REPEATABLE READ | yes |

In a survey, 86% of database administrators said that most or all of their transactions run at READ COMMITTED (Pavlo 2017, cited in a
[2023 paper](https://dl.acm.org/doi/pdf/10.1145/3591243)).

More: [PostgreSQL documentation](https://www.postgresql.org/docs/current/transaction-iso.html),
[an explanation of the levels](https://vladmihalcea.com/race-condition/).

### Researchers find it in many apps

| Study | What it found |
|---|---|
| [ACIDRain](https://www.bailis.org/papers/acidrain-sigmod2017.pdf) | 22 serious bugs in 12 shop apps. More than 2 million websites use them |
| [IsoDiff](http://www.vldb.org/pvldb/vol13/p2773-gan.pdf) | problems in 7 real apps |
| [Ad hoc transactions](https://ipads.se.sjtu.edu.cn/_media/publications/concerto-sigmod22.pdf) | self-made locks in all 8 apps |
| [RaceDB](https://par.nsf.gov/servlets/purl/10617180) | 18 new bugs in 14 apps |

### It has cost money

| Who | What happened |
|---|---|
| [Flexcoin](https://vladmihalcea.com/race-condition/), 2014 | somebody sent many transfers at once and stole 896 bitcoins. The company [closed](https://www.welivesecurity.com/2014/03/05/bitcoin-bank-flexcoin-shuts-down-after-attackers-loot-570000-from-hot-wallet/) |
| [Poloniex](http://globaleconomicanalysis.blogspot.com/2014/03/more-bitcoin-exchanges-hacked-flexcoin.html) | lost 12.3% of its assets |
| [Starbucks](https://www.geekwire.com/2015/security-researcher-exploits-flaw-to-load-starbucks-gift-cards-with-free-money/), 2015 | a gift card could be filled for free, by moving the money twice at once |
| [A shop](https://dev.to/michaelajayi_dev/customers-charged-twice-for-the-same-order-a-race-condition-post-mortem-ojl) | customers paid twice |

### It is getting easier to cause

- **Attackers have better tools.** A [method from 2023](https://portswigger.net/research/smashing-the-state-machine) sends 20 to 30 requests within one millisecond.
- **Generated code has more mistakes.** A [comparison of 470 pull requests](https://www.theregister.com/2025/12/17/ai_code_bugs/) found 1.75 times more logic errors in
  it. We did not check how they measured this.

## Why it may not matter to you

1. **Most apps do not have it often.** Many requests must change the same rows at the same moment.
2. **Teams often find the damage in another way.** For example, a nightly job compares totals. But that is hours later, and it does not show the cause.
3. **IsoWatch does not stop the first loss.** It can only [stop the next ones](concepts/protection.md).
4. **We found nobody who asks for such a tool in public.** Most teams do not know that they have this bug.
5. **You need some setup.** You need PostgreSQL 18, a small change in your app, and a collector if you have several servers.

## Who needs it most

Teams where one row means money, stock or a seat: payments, shops, coupons, tickets, bookings and games.
