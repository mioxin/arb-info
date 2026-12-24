# Load runs

`make qa-load` starts the real services on the synthetic load of [qa/load/profile.yaml](../../qa/load/profile.yaml), measures them with real clients and removes everything again, also after a failure. [targets.md](targets.md) defines the runs, the latencies and the pass rules; [capacity.md](capacity.md) holds the measured results.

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
| `LOAD_MIN_FREE_GB` | A run neither starts nor continues with less free space on any disk it writes to, default 15 |
| `LOAD_DATA` | Existing directory for the volumes of PostgreSQL, NATS and the object store. Default: Docker's own volumes. See [Another disk](#another-disk) |
| `LOAD_EVIDENCE` | Directory of the results, default `.omo/evidence/qa-load`. Without `LOAD_DATA` it must be on the disk that holds the Docker volumes |

A measurement also needs a synchronized clock and `system_threads` + `client_threads` CPU threads. The system then runs on the first ones and the clients on the rest. The functional run does without both, because it gives no latency verdict: it runs on every pull request and shows that streams, REST, browser, logins and counters work and that no event is missing, lost, invalid or shown after it expired.

**The functional run has a smaller input:** 5 assets with 2 of them open instead of 10 with 3 (`functional.assets`, `functional.opportunity_share`). A hosted runner has 4 threads for the system, the clients and the browser together, and could not hold the full input reliably. It runs at the floor of the ramp, with the same venues, sizes, engines and clients as the other runs. `summary.txt` names the input in its second line, `result.json` in `offered`. No number of a functional run belongs in a comparison with a ramp.

A ramp climbs until a step fails; streams and markets that are not ready within 2 minutes fail it too. Then it repeats the highest step that passed. When a repeat fails, it goes on with the next lower step that passed. The ceiling is the first one that holds all its repeats. When the lowest step fails, the ramp makes one more, only to show which stage is the limit, and ends without a ceiling.

## The stand

- PostgreSQL, NATS and the object store in containers with volumes on the disk; Redis in memory; the web workspace; Traefik as the one HTTPS origin.
- As processes: one market-data service per venue, two engines, the API, and the notifier without a bot token, so that it evaluates one rule per view and sends nothing.
- As clients: 100 streams of 20 accounts, spread over the three sizes. One of them reads one message a second and is reported on its own. A reader of the REST snapshot, and one page of the workspace in Chromium with an account of its own.
- The accounts log in one after the other, 500 ms apart, because the API hashes only two passwords at a time. Every account logs in again after `relogin_every`. The hole this makes in its streams is recorded and not expected to hold samples.

### Another disk

With `LOAD_DATA` the run puts the three volumes into a directory of its own there. It removes this directory at the end and touches nothing else. The environment record then describes that disk. Compare a ceiling only with runs on the same storage. On a slow file system such a run measures the bytes of a stored event, not the throughput.

The path may hold only the letters A to Z and a to z, digits and `/ . _ -`. The file system must keep Unix owners and modes, which NTFS does not; the run refuses it. Such a disk can hold an ext4 image file that is mounted before the run. The record then also names the file system that holds the image, and the free space is watched inside the image and on the disk under it.

## Results

| File | Content |
| --- | --- |
| `summary.txt` | The numbers and the verdict of every rule, for reading |
| `result.json` | The same with all histograms, hourly slices, holes and storage growth |
| `<step>-timeline.csv` | Every second: waiting messages and their age for each consumer, CPU of each process |
| `environment.json` | The machine, revision and load definition |

The exit code is 0 only when every judged rule passed. In a ramp the steps above the ceiling fail by design: it exits with 0 when it found a ceiling. `result.json` names a ceiling only when it held all its repeats, and says whether it meets the goal, which includes `ramp.cpu_free`; too little free CPU alone does not fail a step.

Latencies cover only events that arrived. The line "eligible, not seen" next to them counts what did not, also what was still queued when the window closed.

"bus behind the page" counts the revisions that the page reported before the tool itself received them from the bus. This is no fault of the product: the tool waits one second before it compares the two. A rising number shows that the client is too slow. A revision that is still missing then, or was calculated after the page showed it, breaks the rule "shown revisions unknown to the bus"; `browser.unknown_revisions` in `result.json` describes the first 100.

### Which stage is the limit

| Stage | Signs |
| --- | --- |
| Engine | `exchange_to_calculated` grows, `published_share` falls below 1, an engine process uses about one core, or `input.merged_states` or `input.late_states` rises |
| Projection, history, notifier | The consumer's `max_age_s` and `max_waiting` grow through the step; `handled_per_s` is then its ceiling |
| Fan-out (API, Traefik) | `calculated_to_api` grows while the projection has no backlog |
| Browser | `exchange_to_render` grows while `exchange_to_api` does not |
| The client itself | `client.lag`; a step with more than 50 ms in 1 of 100 samples fails |

The services do not tell everything:

- **Queue depth inside an engine** has no counter. It is at most two states per market. An engine that falls behind shows as merged book states.
- **Merged and late book states** come from the line that each engine logs every 30 s, so their window can differ from the step by that much. A few re-announced states are among them: one that waits when a newer state arrives counts as merged, and an old one that a freshly started engine gets counts as late.
- **Revisions missing at a stream** are compared with those missing on the bus by number, not one by one. When the bus missed some itself, a different one lost at the stream can go unnoticed.

CPU of containers excludes Docker's port forwarding, which `system_cpu_free` does include.

## Expected samples

`rules.samples_min` compares with these numbers (`internal/loadprofile/expected.go`), where *r* is the rate, *V* the number of venues, *A* the number of open assets and *f* the expected coverage loss:

| Number | Formula | At 2 updates/s | Functional run |
| --- | --- | --- | --- |
| Signals of one view | A · V · (V − 1) / 2 | 18 | 12 |
| Upserts per stream and hour | 3600 · signals · 2r · (1 − f)² | 257,379 | 171,586 |
| Rendered revisions per hour | 3600 · signals · min(2r, 60) · (1 − f)² | 257,379 | 171,586 |
| REST answers per hour | 3600 / `rest_every` | 3600 | 3600 |

Each update of an open asset's market gives a new revision of its pair with every other venue, so a signal has 2r revisions a second. A page shows at most one revision per frame, at 60 frames a second. With 5 s in 30 min and 2 s in 45 min, f is 0.35 %. A planned login excuses the samples of at most 15 s; a failure after it is an outage and excuses none.

`rules.current_share_min` counts the current signals of every REST answer against the signals of one view. A request that failed or was not made counts as 0.
