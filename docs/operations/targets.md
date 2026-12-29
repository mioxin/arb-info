# Load and recovery targets

The numbers live in [qa/load/profile.yaml](../../qa/load/profile.yaml) and are fixed before a run. This page defines what they mean and what a run on one workstation can prove. `internal/loadprofile` checks the file: every field is required and an unknown one is refused.

A number counts only together with its revision, load, machine and clock. Results with synthetic input are always labelled synthetic.

## Runs

| Run | Purpose | Length | Fields |
| --- | --- | --- | --- |
| Functional | Show on every pull request that the tool and the system work at the floor. It judges lost, invalid and expired events, logins and restarts, not latency. Its input is smaller: `functional.assets` and `opportunity_share` replace those of `input` | 3 min | `functional` |
| Ramp | Find the highest rate that passes: every market sends 2, 3, 4, 5, 6, 8, then 10 updates/s. The ceiling is the highest step that passes and then also holds all its repeats | 10 min a step; 3 repeats | `ramp.updates_per_s`, `step`, `repeat_last` |
| Overload | See how the system degrades at twice the measured ceiling. The latency rules do not apply. Signals may be updated less often, but none may be shown after it expired, and every drop is counted. Withdrawing all signals instead of updating them less often is a collapse, not a pass | 5 min | `overload` |
| Burst | Raise every venue to its documented rate with all assets in opportunity, and judge freshness and recovery | 60 s in every 30 min, for 2 h | `burst` |
| Soak | Show that a day at one rate stays within the rules | 30 min of warm-up, a 24 h window, 26 h in all | `soak` |

- **Floor** (`ramp.floor`, 2 updates/s): the lowest acceptable rate. Below it the legs of a signal are often further apart than `max_leg_difference_ms` allows.
- **Goal** (`ramp.goal`, 5 updates/s): the rate to reach with `cpu_free`, 30 %, of the system's CPU left. If it is missed, at least the floor must pass and the reason is reported. So far the goal is missed and the floor is [not held reliably](capacity.md#result).

## Recovery

| Target | Value | Definition |
| --- | --- | --- |
| RPO | at most 1 h | From the moment of destruction back to the newest restored row of a writer that inserts once a second |
| RTO | at most 4 h | From the moment of destruction until an authenticated client sees a fresh signal through the ingress. At most 3 h of it are scripted (`rto_scripted`); the rest is for people |
| WAL archiving | every 5 min | `archive_timeout`, the longest time a quiet database keeps a change out of the backup store |

Redis, JetStream, the 24-hour L2 archive and the metrics are not restored. Live books are collected anew.

## Latency

| Term | Definition |
| --- | --- |
| Exchange to API | Receipt at the client minus the latest `source_time_ms` among the legs whose `book_version` is new in this revision. Snapshots and refreshes are counted but not timed |
| Exchange to render | The same start, up to the first animation frame that shows the revision |
| REST age | Age of the newest book in an authenticated response, read every `rest_every` |
| p95 | Read from a histogram with bounds at exactly 400 and 800 ms. The target is 800 ms (`p95_ms`); the share within 400 ms is reported (`report_share_ms`) |

Latency covers only the events that arrive. A report therefore shows the eligible, seen, skipped and invalid events, the merged book states and the drops next to every p95. Telegram is measured separately and is not part of the 800 ms.

## Pass rules

The table leaves out two kinds of run. Both are judged by `unexplained_drops`, `heartbeat_hole_max`, `restarts`, refused requests, expired signals, invalid events and revisions that never were on the bus. In addition:

- **Functional:** `samples_min`, streams without samples, bus messages that the client missed, and the rules for a functional run below the table.
- **Overload:** `current_share_min`.

| Field in `rules` | Ramp step | Soak | Burst |
| --- | --- | --- | --- |
| `input_rate_min`: achieved share of the nominal input rate | yes | yes | reported |
| `p95_ms` for API and render | yes | yes | reported |
| `unexplained_drops`: every drop is counted and explained | yes | yes | only where declared, each visible as a gap |
| `merged_max`: share of book states that a newer one replaced before the engines calculated with them | yes | yes | reported |
| `backlog_age`: age of the oldest waiting message of history, projection and notifier. Above `max` for at most `tolerated` | yes | yes | the time of a burst and `burst_recovery` after it do not count; `tolerated` starts after them, so a recovery may take 70 s |
| `backlog_age.window_share_max`: share of the time the stream keeps messages | yes | yes | yes |
| No expired signal shown as current (always zero, not configurable) | yes | yes | yes |
| No request, stream or login refused by a [limit of the API](../reference/limits.md#accounts-and-api) since the clients started (always zero, not configurable) | yes | yes | yes |
| `samples_min`: share of the expected signals that the engines published, and of the expected samples for API, REST and render, over the window and in each hour | yes | yes | no |
| `current_share_min`: share of the expected current signals that the REST answers held | reported | reported | yes, outside the bursts and `burst_recovery` |
| `coverage_loss_extra`: allowed above the expected loss, which is `sync_for` / `reconnect_every` + `gap_recovery_max` / `gap_every` | no | yes | no |
| `heartbeat_hole_max` and `restarts`, out-of-memory kills included | yes | yes | yes |
| `memory_growth_max`: the last 4 h against hours 2 to 6 | no | yes | no |
| `pruning_seen`: the archive deleted segments older than 24 h | no | yes | no |

`cmd/load-verify/rules.go` applies these rules, together with some that keep a measurement honest: every stream delivered events that had not expired, no event was invalid, the page showed no revision that never was on the bus, and the client itself was not late. In a functional run also the page timed a revision, no REST request failed and every account logged in again. [load-runs.md](load-runs.md) explains how to run them and how the expected samples are calculated. Memory growth and pruning belong to the soak, which has no mode of its own yet.

## Synthetic load

`load-verify render` turns the profile into one feeds file per venue, a topology and a partitions file.

- **Rate.** Every market sends the same number of updates per second. In a burst run each venue rises to its documented rate for `burst.duration` at every multiple of `burst.every` on the wall clock, so separate processes burst together. The clocks must therefore be synchronized.
- **Phase.** The updates of all markets are spread evenly over one update interval of the wall clock, which puts two venues of an asset a quarter of it apart. Without this, two venues that tick almost together exceed `max_leg_difference_ms` at 2 updates/s by timer jitter alone, for a whole run.
- **Prices.** Each mid walks at most `band_ticks` from its centre and is pulled back to it. Each side always holds exactly `depth_levels` levels.
- **Opportunities.** Exactly `opportunity.share` of the assets is open at any time; the assets take turns every `rotate_every`. The centres of an open asset lie `gap_ticks` apart from venue to venue, which makes every venue pair profitable at every size. A venue changes over at its next update, so the change takes up to one update interval.
- **Faults.** Reconnects and gaps are spread within 10 % around their period, so the markets do not fail together. A gap lasts about 1 s. A duplicate replaces one update; its period is counted in records at the base rate, so duplicates come more often in a burst.

The numbers for band, scale and gap were chosen by calculation, and `TestLoadFeedsStayInBounds` confirms them. It simulates 30 minutes in the normal test run. After a change to the generator or to `input`, run the whole 26 hours at 2 and 10 updates/s, which takes some minutes:

```sh
ARB_TEST_LOAD_SIMULATION=26h go test -timeout 60m -run TestLoadFeedsStayInBounds -v ./internal/marketdata/synthetic
```

A soak is refused while `soak.updates_per_s` or `environment.region` is null.

## What one workstation can prove

| Target | Can prove | Cannot prove |
| --- | --- | --- |
| p95 of at most 800 ms | From receipt in our process to client and browser frame, at the declared rate, on 4 threads of this machine | The way from an exchange, users' networks, the production hardware, and p95 at the documented venue rates, which are 5 to 25 times the floor and are reached only in bursts |
| 24 h at the admitted coverage | A continuous synthetic day with 40 markets on a throwaway cluster | The production cluster, and any live data, since no venue is admitted |
| 100 WebSocket clients | 100 real streams through the ingress | 100 separate networks; loopback is kinder than the internet |
| RPO of at most 1 h | Loss after destroying the cluster | Survival of the production backup store |
| RTO of at most 4 h | A scripted rebuild with a one-day database | A database with 7 days of signals, which is estimated, and the production hardware |
| 99.5 % availability a month | That the probe works | The number |

Source-to-receipt time and the share of usable clocks are constant on synthetic input. Reports mark them as not measured (synthetic).

## Environment record

`load-verify env` writes `environment.json` next to the results. It measures the disk of `-disk DIR`, by default the one that holds this file; it must be the disk that holds the database, and a file system in memory is refused. For an image file it also names the file system that holds the image. The disk type is `unknown` where the kernel cannot tell it, as behind a USB bridge. The record holds CPU, threads, memory, file system, disk type, free space and time of a synced write, kernel, tool versions, clock state, revision, tree state, digests of the load definition, and the number of containers that were already running. It contains no host, user or container names and no addresses.
