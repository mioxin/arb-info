# Load runs

`make qa-load` starts the real services on the synthetic load of [qa/load/profile.yaml](../../qa/load/profile.yaml), measures them with real clients and removes everything again, also after a failure. [targets.md](targets.md) defines the runs, the latencies and the pass rules.

## Running

```sh
make qa-load                                 # functional, about 5 minutes
make qa-load LOAD_MODE=ramp                  # find the ceiling
LOAD_RATE=3 make qa-load LOAD_MODE=overload  # 3 = the measured ceiling
make qa-load LOAD_MODE=burst                 # 2 hours, at the floor between the bursts
```

| Variable | Meaning |
| --- | --- |
| `LOAD_MODE` | `functional` (default), `ramp`, `overload` or `burst` |
| `LOAD_RATE` | Updates/s of every market. Required for an overload, where it is the measured ceiling; refused for a ramp; default `ramp.floor` |
| `LOAD_PROFILE` | Another profile in this repository, for a trial with shorter steps. The environment record holds its digest |
| `LOAD_MIN_FREE_GB` | A run neither starts nor continues with less free disk space, default 15 |
| `LOAD_EVIDENCE` | Directory of the results, default `.omo/evidence/qa-load`. It must be on the disk that holds the Docker volumes |

A measurement also needs a synchronized clock and `system_threads` + `client_threads` CPU threads. The system then runs on the first ones and the clients on the rest. The functional run does without both, because it gives no latency verdict: it runs on every pull request and shows that streams, REST, browser, logins and counters work and that no event is lost, invalid or shown after it expired.

## The stand

- PostgreSQL, NATS and the object store in containers with volumes on the disk; Redis in memory; the web workspace; Traefik as the one HTTPS origin.
- As processes: one market-data service per venue, two engines, the API, and the notifier without a bot token, so that it evaluates one rule per view and sends nothing.
- As clients: 100 streams of 20 accounts, spread over the three sizes. One of them reads one message a second and is reported on its own. A reader of the REST snapshot, and one page of the workspace in Chromium with an account of its own.
- Every account logs in again after `relogin_every`. The hole this makes in its streams is recorded and not expected to hold samples.

## Results

| File | Content |
| --- | --- |
| `summary.txt` | The numbers and the verdict of every rule, for reading |
| `result.json` | The same with all histograms, hourly slices, holes and storage growth |
| `<step>-timeline.csv` | Every second: waiting messages and their age for each consumer, CPU of each process |
| `environment.json` | The machine, revision and load definition |

The exit code is 0 only when every judged rule passed. In a ramp the steps above the ceiling fail by design: it exits with 0 when the last passing step held in all its repeats.

### Which stage is the limit

| Stage | Signs |
| --- | --- |
| Engine | `exchange_to_calculated` grows, `published_share` falls below 1, an engine process uses about one core, or `drops.book_states` rises |
| Projection, history, notifier | The consumer's `max_age_s` and `max_waiting` grow through the step; `handled_per_s` is then its ceiling |
| Fan-out (API, Traefik) | `calculated_to_api` grows while the projection has no backlog |
| Browser | `exchange_to_render` grows while `exchange_to_api` does not |
| The client itself | `client.lag`; a step with more than 50 ms in 1 of 100 samples fails |

The services do not tell everything. No counter exists for the queue depth inside an engine, nor for the book states that reach the calculation only after `max_age_ms` and therefore give no signal; the second shows as `published_share` below 1. The engines merge no book states, so the merged number is always 0. CPU of containers excludes Docker's port forwarding, which `system_cpu_free` does include.

## Expected samples

`rules.samples_min` compares with these numbers (`internal/loadprofile/expected.go`), where *r* is the rate, *V* the number of venues, *A* the number of open assets and *f* the expected coverage loss:

| Number | Formula | At 2 updates/s |
| --- | --- | --- |
| Signals of one view | A · V · (V − 1) / 2 | 18 |
| Upserts per stream and hour | 3600 · signals · 2r · (1 − f)² | 257,379 |
| Rendered revisions per hour | 3600 · signals · min(2r, 60) · (1 − f)² | 257,379 |
| REST answers per hour | 3600 / `rest_every` | 3600 |

Each update of an open asset's market gives a new revision of its pair with every other venue, so a signal has 2r revisions a second. A page shows at most one revision per frame, at 60 frames a second. With 5 s in 30 min and 2 s in 45 min, f is 0.35 %.
