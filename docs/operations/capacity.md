# Capacity

Measured on 2026-12-23 at revision `d22600e`, with synthetic input. [targets.md](targets.md) defines the targets and rules, [load-runs.md](load-runs.md) the runs and the expected samples.

## Result

- **The ceiling was 2 updates/s in every market on 2026-12-23, but this machine does not hold it reliably.** That day it held all three repeats, with 36 % of the system's CPU free. On 2026-12-24 [all five steps at this rate failed](#again-at-2-updatess-before-and-after-the-change), two of them with the services unchanged since then: history fell behind, by up to 35 s, while signals still reached users well within the limit. This rate is the floor, so the floor is not safely met. **The goal of 5 is missed.**
- At 3 updates/s users notice nothing (p95 at most 100 ms), but history and the notifier fall behind.
- At 4 updates/s users saw no current signal at all. Since [the change of 2026-12-24](#overload-with-slots) they see all of them, updated less often.
- After a one-minute burst the current signals return after 4 to 7 minutes. Allowed is 1 minute.
- Two things stand in the way of the goal: the CPU, mostly for pricing, and one durable commit for every event in history and in the notifier. **On 4 threads the goal may be out of reach.** It is not pursued for now, see [the decision](#work-chosen-for-87).

## Conditions

| | |
| --- | --- |
| Machine | Intel Core i5-8500, 6 threads, 15 GB of memory, Linux 7.0 |
| Split | 4 threads for the system, 2 for the clients and the browser |
| Disk | SSD behind USB, ext4; one synced write takes 2.1 to 3.9 ms |
| Load | 10 assets on 4 venues (40 markets), 50 levels per side, 3 sizes, 3 assets with an opportunity |
| Clients | 100 streams (one of them slow on purpose), one REST reader, one browser page |
| Services | 2 engine processes with 5 assets each; the first also runs history and projection |

The clock was synchronized and one unrelated container was running.

## Runs

| | Ramp, 2/s (4 steps) | Ramp, 3/s | Overload, 4/s | Burst, 2/s between bursts |
| --- | --- | --- | --- | --- |
| Length | 10 min each | 10 min | 5 min | 2 h, 4 bursts |
| Verdict | pass | fail: backlog | fail: current signals | fail |
| Exchange to API, p95 | ≤ 50 ms | ≤ 100 ms | 17.5 s (maximum) | 67 % within 800 ms |
| Exchange to render, p95 | ≤ 50 ms | ≤ 100 ms | nothing shown | ≤ 100 ms, of what was shown |
| Current signals in REST answers | ≥ 99.8 % | 99.8 % | 0 % | 82 %, bursts and recovery excluded |
| Oldest waiting: history | ≤ 1.0 s | 268 s | 243 s | 765 s |
| Oldest waiting: notifier | ≤ 0.9 s | 199 s | 212 s | 725 s |
| Oldest waiting: projection | ≤ 0.1 s | 0.1 s | 15.7 s | 190 s |
| System CPU free | 36 % | 15 % | 4 % | 26 % on average |

No run showed an expired signal, dropped a book or restarted a service.

**Overload.** The engines still published 87 % of the expected signals, but every one of the 3.5 million received events had expired on arrival. The calculation alone finished 1.5 to 2 s after the exchange time, and a signal expires after 2 s. The projection then added up to 16 s.

**Burst.** The engines sent about 2,200 events/s, the projection handled 410 to 520, depending on where the burst is cut. Its age was back below 1 s only 261, 349, 435 and 348 s after the four bursts.

- History and the notifier never caught up. The stream dropped events before they were read: 546,693 of history and 373,139 of the notifier. All are recorded as gaps.
- Each gap asks the engines to publish all active signals again. While gaps lasted, this raised the load between the bursts from 216 to 270 events/s.
- The API disconnected the browser page once as too slow, 42 s after the last burst; it was connected again 15 s later. The other seven disconnects in its log are the client that is slow on purpose.
- The page showed 5 revisions of 421,140 that the measuring tool did not know. See [Five unknown revisions](#five-unknown-revisions).

## Ceiling of each stage

"At least" means that the stage was not the limit in any run.

| Stage | Ceiling | Seen in |
| --- | --- | --- |
| Engine | about 70 priced book states/s per process | Overload: 87 % of 80 offered; the rest was too old to price |
| Projection | 410 to 520 events/s without free CPU, up to 690 with some | Burst and overload |
| History | 169 to 185 events/s at 3 updates/s, 125 at 4; about 325 with the feeds stopped | Ramp, overload, probes |
| Notifier | 201 to 220 events/s at 3 updates/s, 174 at 4 | Ramp, overload, probes |
| Fan-out (API and Traefik) | at least 15,600 frames/s to 99 streams | Overload |
| Browser | at least 108 revisions/s; too slow once while a backlog was delivered | Ramp at 3/s, burst |

`handled_per_s` of a burst counts dropped events as handled. Without them history did about 201 events/s, not 277, and the notifier about 226.

## Streams of one API process

An API process accepts 200 streams, then answers 503. **This number is calculated. Nobody has run 200 streams in the full system;** the runs above had 100.

- At 2 updates/s a stream gets 72 frames/s. The fan-out carried at least 15,600 frames/s, which is 216 streams.
- Memory leaves room. The code that serves streams, measured alone with signals of 6 KB and 220 events/s, without TLS, database and logins, took 34 MB with 200 streams and 27 MB with 100, about 65 KB more per stream. In the full system the process took at most 293 MiB with 100 streams, mostly for password checks. Kubernetes allows it 384 MiB.
- Not covered: the buffers that the kernel keeps for clients that read slowly.

`make qa-access` opens 200 streams to show that the limit works. They are idle, so it says nothing about the capacity. The process took 225 MiB then, right after the logins of 40 accounts.

## Events per second

Three open assets on four venues give 18 signals in each of the 3 views. Each signal gets a new revision when either leg updates:

> events/s = 3 views × 18 signals × 2 × rate = **108 × rate**

| Updates/s | 1 | 2 | 3 | 5 | 10 |
| --- | --- | --- | --- | --- | --- |
| Calculated | 108 | 216 | 324 | 540 | 1,080 |
| Measured | 107.3 | 216.0 | 323.8 | | |

At 2 and 3 updates/s withdrawals and markers add less than 1 event/s. At 1 update/s the formula fits only by chance: 69 updates of signals and 38 withdrawals, see [Storage](#storage).

## Hypotheses

| | Hypothesis | Verdict | Numbers |
| --- | --- | --- | --- |
| H1 | A book state costs about 12 ms of engine CPU, so a process handles about 85/s | **Partly confirmed** | The engine without consumers used 0.51 cores for 40 states/s and 0.80 for 60, which is 13 ms a state. It reached about 70/s. That the cost does not depend on profit was not tested |
| H2 | History handles 150 to 200 events/s, limited by one durable commit per event | **Partly confirmed** | 169 to 185/s at 3 updates/s, and the commit is the largest cost. But it handled 216/s at 2 updates/s and about 325/s with the feeds stopped, so the busy CPU counts too |
| H3 | 2, 5 and 10 updates/s give 155, 380 and 765 events/s | **Refuted** | 216, 540 and 1,080; the first is measured, the others follow from the formula |
| H4 | Under overload all signals are withdrawn instead of being updated less often | **Confirmed** | 0 % current signals at 4 updates/s. Each stream got about 12,000 withdrawals in 5 minutes, against 54 in 10 minutes at 2 updates/s |

## What limits history and the notifier

Three runs of 4 minutes at 3 updates/s (324 events/s), each run once:

| Variant | History, events/s | Notifier, events/s | CPU free |
| --- | --- | --- | --- |
| Unchanged | 168.9 | 201.2 | 15 % |
| PostgreSQL with `synchronous_commit=off` | 283.7 | 323.1, keeps up | 8 % |
| The same, and the NATS store in memory | 289.9 | 322.8, keeps up | 8 % |

- **The commit is the largest cost.** In the unchanged run 574 of 632 samples of busy database connections waited for the write-ahead log.
- **The NATS store is not a limit.** Moving it to memory changed almost nothing.
- **Round trips on a busy CPU are the second cost.** Without the commit wait history stopped at about 285 events/s under load, but emptied its backlog at 920 or more once the feeds had stopped.

Time that history needs for one event, which is 1 / its rate while events wait:

| | Durable commit | Without the wait | Difference: the commit |
| --- | --- | --- | --- |
| At 3 updates/s | 5.9 ms | 3.5 ms | 2.4 ms |
| Feeds stopped (the notifier emptied its backlog too in the first case) | 3.1 ms | 1.1 ms | 2.0 ms |

600 samples of its connections in each run split the time at 3 updates/s:

| | Durable commit | Without the wait |
| --- | --- | --- |
| PostgreSQL works or waits for the log | 2.7 ms | 0.3 ms |
| Transaction open, waiting for the next statement | 1.7 ms | 1.7 ms |
| Outside a transaction: acknowledgement, next message, own work | 1.5 ms | 1.5 ms |

The goal needs 540 events/s, which leaves 1.85 ms for an event.

## Storage

| | 1 update/s, 2 h | 2 updates/s, mean of 4 × 10 min | 3 updates/s, 10 min |
| --- | --- | --- | --- |
| Database | 674 MB/h | 132 MB/h | 76 MB/h; history handled only 57 % of the events |
| Withdrawals, all views | 38 per s | 0.27 per s | 0.29 per s |
| Write-ahead log | 1,176 MB/h | 936 MB/h | 784 MB/h, also too low |
| Archive of books | 10 MB/h | 13 MB/h | 16 MB/h |
| Database, per event handled by history | 1,746 bytes | 170 bytes | 114 bytes |
| Write-ahead log, per event and consumer | 1,522 bytes | 602 bytes | 537 bytes |
| Archive, per book state | 71 bytes | 45 bytes | 37 bytes |

A further run of 1 h at 2 updates/s gave the same: 132, 934 and 13 MB, growing evenly. This run and the one at 1 update/s used a slower disk and measure bytes only; the 1 h run also ran with `synchronous_commit=off`, because that disk is too slow for durable commits at this rate.

**The size of the database depends on how often signals open and close, not on the rate.** History stores every opening and every withdrawal, and an open signal every 5 s. Net profit that moves by 10 % is stored too, but is not counted here:

> bytes = 2.4 KB × (openings + withdrawals) + 3.2 KB × (open signals × seconds / 5)

| Run | Openings + withdrawals | Rows of the 5 s rule | Formula | Measured |
| --- | --- | --- | --- | --- |
| 1 update/s, 2 h | 551,000 | taken as 0; at most 26,000, which would lower the 2.4 KB to 2.3 | sets the 2.4 KB | 1,348 MB |
| 2 updates/s, 1 h | 2,736 | about 38,700 | sets the 3.2 KB | 132 MB |
| 2 updates/s, 10 min | 324 | 6,480 | 22 MB | 22 MB |
| Burst, 2 h, the 68 % that history read | about 307,000 | about 53,000 | 925 MB | 895 MB |
| Overload, 5 min, the 26 % that history read | about 19,000 | about 900 | 49 MB | 48 MB |

- The two sizes include indexes, the row of each signal and the tables of the notifier. Rows are calculated from the events; for the burst and the overload this assumes that the events history read were an average share. In the 1 h run they were also counted: in 58 minutes 37,304 rows of the 5 s rule were stored, against 37,600 calculated, and a row of the event table took 3.1 KB. The 2.4 KB were not checked by counting: at 2 updates/s openings and withdrawals are too few.
- **Why signals flap at 1 update/s:** the venues of an asset update a quarter of a second apart, so the legs of most pairs are in turn 250 and 750 ms apart, and 500 ms are allowed. This predicts 36 withdrawals per second and 67 % of the expected signals published; measured were 38 and 64 %. An independent check fits too: four of six pairs would be current for 750 ms of each second and two always, which is 83 % current signals in REST answers; measured were 81 %. The recorded reasons were not read. At 2 updates/s the legs are at most 375 ms apart.
- **Signals are kept for 7 days. At the measured loads that takes 22 GB** (steady signals, 2 updates/s) **to 113 GB** (flapping, 1 update/s). The burst run lies at 75 GB with a third of its events lost, and at about 112 GB with all of them. The former 30 days would have taken 95 to 490 GB. The notifier still keeps its deliveries for 30 days; they are inside the measured sizes and were not measured apart, so the real need is somewhat higher. These are extrapolations, not bounds: more open assets or more flapping need more. All have 3 of 10 assets open, except during the bursts. Which end real markets are near is not known.
- Storing an open signal less often than every 5 s helps only near the lower end. Against flapping, only fewer openings and withdrawals help, or fewer bytes for each.
- **The signal stream keeps minutes, not an hour.** Its limit of 1 GiB holds 41 minutes at 1 update/s, 14 at 2, 9 at 3 and, calculated, 5.5 at 5. An event takes about 6 KB, at 1 update/s 4 KB, because withdrawals are small.

## Work chosen for #87

**Decision of 2026-12-24: #87 ends after step 1, without a higher rate.** The first real prices will come from periodic snapshots, minutes apart ([#96](https://github.com/mioxin/arb-info/issues/96)), not from a continuous stream. Cheaper pricing, faster consumers and the recovery after a burst are deferred until such a stream is needed. What follows is the plan for that time.

In this order:

1. **Latest-state slots at the engine input (E1). Done**, see [Overload with slots](#overload-with-slots). The overload collapsed, so this was needed. With at most one round of 20 markets waiting, at 13 ms each, a state waits about 0.3 s instead of up to 2 s.
2. **Cheaper pricing (E2).** The goal allows 2.8 of the 4 cores. For 5 updates/s, pricing grows with the states, history and projection with the events, and the rest in a straight line:

   | Cores | 2 updates/s | 3 updates/s | 5 updates/s |
   | --- | --- | --- | --- |
   | Pricing, 13 ms a state | 1.0 | 1.6 | about 2.6 |
   | History and projection inside the first engine | 0.22 | 0.24, with a backlog | about 0.55 |
   | Everything else | 1.14 | 1.42 | about 2.0 |

   Beside the last two rows 0.25 cores remain for pricing, so **it would have to become about 10 times cheaper**, or 5 times if history and projection also cost half. Neither E2 nor step 3 reaches the goal alone.

   **E2 also has to end the false withdrawals of merging:** the engine takes all waiting states of an asset and evaluates the asset once. Another order of the slots would not be enough. This changes the interface of the engine.
3. **Cheaper consumers: history and the notifier.** One change at a time, the simplest first:

   | Change | Saves | Risk |
   | --- | --- | --- |
   | **a. Pipelining:** send the statements of a transaction together, for an ordinary history event in about 2 round trips instead of 7 | up to about 1.2 of the 1.7 ms between statements, less in the notifier, which decides on what it reads | Low: same statements, same order, same commit |
   | **b. C1:** the stored offset drives the consumer, without acknowledgements | part of the 1.5 ms outside a transaction | The stream needs a stored identity, or a recreated stream is misread |
   | **c. C2 for the consumers' transactions only:** `synchronous_commit=off` | the commit, 2.0 to 2.4 ms | A crash loses the last commits; only with b does the stream repeat them |
   | **d. Instead of c, several events per transaction** | most of the commit, and shares the offset and epoch statements | As b. In addition the fence must be checked for each event inside the batch, one bad event must not reject the others, and in the notifier the locks last longer |

   - **a and b cannot reach 540 events/s alone:** a commit of 2.0 ms for each event allows at most 500.
   - **After a (and E2), measure** the rate at 3 updates/s and the time between statements. If both consumers then hold 324 events/s, b can wait until E2 allows a higher rate.
   - **After b, measure** the time of an event at the highest rate the engines then reach. Above 1.85 ms, go on.
   - **Before c, check** that NATS still has the events PostgreSQL lost after a power failure. If not, or if c is too slow, choose d, which keeps every commit durable.
   - **C2 must never apply to the whole server or to the sender.** The sender's claim must be durable before the message goes out, or it can go out twice. While the claim commits durably, everything committed before it is durable too, so c is safe for the notifier's consumer.
   - An acknowledgement without waiting is no shortcut: the server hands out the next message only after it.

Also for #87:

- **Limit the events of a burst.** E1 and E2 let the engines price more, not less. To recover within 60 s the projection could take about 700 to 900 events/s during a burst, not 2,200: what it handled in the burst, plus what it had to spare in the minute after. Either a market is priced less often in a burst, or the projection becomes faster.
- **The projection needs room as well.** The goal gives it 540 events/s, more than it handles without free CPU.
- **Gaps should not add load.** One refresh every 2 s from each consumer keeps an overload going.

### Overload with slots

The overload of 4 updates/s for 5 minutes, repeated on 2026-12-24 on the same machine, once before and once after the change:

| | Queue | Slots |
| --- | --- | --- |
| Verdict | fail: current signals | pass |
| Current signals in REST answers | 0 % | 100 % |
| Exchange to API, p95 | 20.3 s (maximum) | ≤ 300 ms |
| Exchange to render, p95 | nothing shown | ≤ 300 ms |
| Exchange to calculated, p95 | 1.9 s | ≤ 275 ms |
| Published share of the expected signals | 85.5 % | 86.0 % |
| Book states merged | not counted | 15.8 % |
| Book states too old at the calculation | not counted | 0 |
| Oldest waiting: projection | 18.3 s | 0.2 s |
| Oldest waiting: history and notifier | 243 s and 208 s | 199 s and 155 s |
| System CPU free | 5 % | 6 % |

Both columns are revision `5dbfb1d`, the second with the change. The engines calculate as much as before, but with the newest books. History and the notifier still fall behind. The burst was not repeated.

### Again at 2 updates/s, before and after the change

On 2026-12-24 a ramp step of 10 minutes after the change failed: history was more than 1 s behind for 218 s, 10 s are allowed. So the two versions were then run in turn, each step 10 minutes long, with the load of other programs on the machine recorded:

| | Run 1, before | Run 2, after | Run 3, before | Run 4, after |
| --- | --- | --- | --- | --- |
| Verdict | **fail: backlog** | **fail: backlog** | **fail: backlog** | **fail: backlog** |
| History above 1 s, longest | 138 s | 306 s | 35 s | 106 s |
| Oldest waiting: history | 15.7 s | 35.0 s | 3.2 s | 7.9 s |
| Exchange to API, p95 | ≤ 50 ms | ≤ 300 ms | ≤ 50 ms | ≤ 100 ms |
| Current signals in REST answers | 99.6 % | 99.8 % | 99.8 % | 99.6 % |
| Withdrawals per stream | 115 | 187 | 54 | 137 |
| Book states merged | not counted | 237 | not counted | 143 |
| CPU of both engines | 1.27 cores | 1.30 cores | 1.25 cores | 1.29 cores |
| System CPU free | 32 % | 27 % | 34 % | 29 % |
| CPU of other programs, worst 30 s | 0.39 cores | 0.58 cores | 0.19 cores | 0.41 cores |

- **2 updates/s do not hold reliably, also without the change.** The backlog rule failed in all four runs, every other rule passed. On 2026-12-23 all four steps at this rate had passed with less than 1.1 s of backlog.
- **Whether the change makes the backlog worse is undecided.** The runs after it were worse in both pairs. The rule for reading the comparison was fixed before run 1: a failed run does not count when other programs used more than 0.5 cores for 30 s. That was so in run 2.
- The rule had been changed once before run 1, after two trials of 40 s: its limits for disk traffic of other programs and for disk reads were not above what the idle machine reaches by itself. The old limits would have given the same verdict.
- **Merging can withdraw a signal whose opportunity never stopped**, see [the decision on slots](../decisions/lifecycle.md#engine-host-and-publication-task-23). Usual are 54 withdrawals per stream in 10 minutes. That merging caused the extra ones in runs 2 and 4 is inferred from the counts and from a reproduction of the effect; the runs did not record the reasons. Run 1 had extra ones without merging.
- **The engines used 2.6 % and 3.2 % more CPU after the change**: the first engine, which also runs history and the projection, 1.5 % and 2.8 %, the second 4.1 % and 3.8 %. The cause is not examined.
- The latency stayed far below the limit of 800 ms.
- Why history falls behind is not known. Most backlogs began while other programs used CPU, but not all, so this link is only a hypothesis.

## Five unknown revisions

In the burst run the page showed 5 revisions that the measuring tool could not find among the published ones. The rule allows none, so the run fails it. A functional run later had one such revision of 12,819.

**The tool can look too early; this is shown.** It listens to the bus itself, and it looked a revision up once, when the report of the page arrived, which happens every 250 ms. When a frame came just before a report, the page could be faster than the tool's own reading of the bus.

To show it, a trial version looked each missing revision up again after one second and recorded both lookups. Four functional runs at 2 updates/s:

| Work beside the run | Revisions shown | Missing at first | Found by the second lookup |
| --- | --- | --- | --- |
| None | 12,841 | 2 | 2 |
| 4 busy loops on the 2 client threads | 12,675 | 0 | |
| 10 busy loops, twice | 12,340 and 12,345 | 9 and 1 | all |

- Of the 12, ten messages reached the tool 0.1 to 10.4 ms after the report. Two had reached it 18 and 49 ms before, but were not stored yet.
- All 12 were calculated 8 to 43 ms before the frame that showed them, so the page showed nothing that did not exist yet.
- In each case the tool knew the revision just before the missing one, so it had not forgotten anything. The page had been live for 8 to 76 s, so no login was involved.

**The tool now handles every report one second after it arrived**, with a single lookup. A revision that is not on the bus by then fails the rule, except in the first second of a page, where it counts as part of the snapshot. A revision calculated after the frame that showed it always fails. Two functional runs of this version passed with 12,826 and 12,347 revisions shown, the second beside 10 busy loops. In the second the bus was behind the page once, by 0.1 ms.

**Not shown: that the 5 of the burst and the one of the functional run had this cause.** Their results hold neither time nor name. It is likely: one early look can miss several revisions at once, the 99 measured streams had no missing and no invalid revision, and no known revision was shown later than 2.2 s after its start, while the tool remembers 30 s. No burst was run with either version.

All functional runs named here used the full input of 10 assets; later ones use 5, because a hosted runner cannot hold the full input reliably.

## Limits of this evidence

- The input is synthetic. Time from an exchange to our receipt and usable clocks were not measured.
- One machine, and one disk for everything but two storage runs. Clients and browser ran on the same host, without a real network.
- Nothing below 2 updates/s was measured as a ramp step, and nothing between 2 and 3. So the rate that holds reliably is not known.
- The three variants, the overload and the burst run each ran once. Times per event are derived from them, not measured directly.
- The notifier ran at its cheapest: one rule per view, and nothing was sent.
- 5 updates/s was never run. Its CPU is extrapolated from 2 and 3, and at 3 history and the notifier did less than their full work, so the real need is higher.
- Storage at 3 updates/s comes from one 10-minute step, and the 7-day sizes extrapolate hours.
- Late and merged book states had no counter on 2026-12-23. The 87 % of that overload is the only sign of them.
- Nothing ran on Kubernetes.
