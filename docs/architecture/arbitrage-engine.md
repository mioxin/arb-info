# arbitrage-engine

Compares the books of each asset on every pair of venues, calculates the result for every preset and size, and publishes each signal as it appears, changes and ends. One engine process also hosts two consumers of its own events: *history*, which writes PostgreSQL, and *projection*, which keeps the current signals in Redis.

| | |
| --- | --- |
| Inputs | Books from NATS Core, topology file, ownership rows in PostgreSQL, refresh requests |
| Outputs | `signal.upsert.v1`, `signal.withdraw.v1`, `signal.epoch.v1` in JetStream, history in PostgreSQL, projection in Redis |
| State | Calculation state in memory only. Ownership and history in PostgreSQL |
| HTTP | `/health`, `/ready`, `GET /metrics`, `GET /v1/partitions` |
| Settings | [Configuration](../reference/configuration.md#arbitrage-engine) |

## Parts of the process

```mermaid
flowchart TB
    books["NATS Core<br/>book states"]
    sup["Supervisor<br/>polls ownership every second"]
    input["Engine input<br/>one slot per market"]
    host["Engine host<br/>one goroutine"]
    pub["Publisher<br/>bounded queue"]
    js["JetStream<br/>stream SIGNALS"]
    hist["History consumer"]
    proj["Projection consumer"]
    pg["PostgreSQL"]
    redis["Redis"]

    sup -->|"reads and claims rows"| pg
    sup -->|"starts and stops partitions"| host
    sup -->|"starts and stops"| hist
    sup -->|"starts and stops"| proj
    books -->|"complete book"| input
    input -->|"first invalid, then latest book"| host
    host -->|"signal change"| pub
    pub -->|"message with ID"| js
    js -->|"one message at a time"| hist
    js -->|"one message at a time"| proj
    hist -->|"one transaction per message"| pg
    proj -->|"one script per message"| redis
```

## Calculation

The topology file lists assets, venues, fees and sizes. For each asset, pair of venues, preset and size there is one small engine (`internal/engine`). It looks at both directions.

A route is calculated only while both books are ready, neither is older than `max_age_ms`, and their exchange times are at most `max_leg_difference_ms` apart. `internal/pricing` walks the price levels for the requested size and subtracts the fees in exact decimal arithmetic. It never uses floating point.

- A positive, eligible result creates an episode or adds a revision to it.
- The signal expires when its older book does: source time plus `max_age_ms`.
- When the condition ends, the engine withdraws the signal with a reason: `no_opportunity`, `stale_book` (too old, or the two times too far apart) or `invalid_book`.
- Every 250 ms a sweep withdraws signals whose books have gone silent.

The engine is deterministic: the same books at the same times give the same output ([ADR 0022](../adr/0022-deterministic-engine.md)). The amounts are explained in the [contract](../contracts/v1/README.md#money-and-reproducibility).

## Engine input

One goroutine runs all engines of a process, so books can arrive faster than they are calculated. They wait in one *slot* per market, not in a queue. A newer book replaces the one that still waits. That is possible because every book is complete. An engine that falls behind therefore calculates less often, but with the newest books.

- **An invalid book is not skipped.** The first invalid state that waits is kept and applied before the latest one. An episode therefore never continues across an invalid book. A change of the book's epoch alone is not kept.
- **Markets take turns**, one state each, so a busy market cannot hold up the others.
- **Two counters are in the log**, every 30 seconds, and in the [metrics](../reference/metrics.md#arbitrage-engine): `merged_books`, states that were replaced before the calculation, and `late_books`, states that were already older than `max_age_ms` when an engine got them.

Merging has two known effects:

- A short time without profit between two merged books can be missed. The episode then looks continuous.
- When one venue's new book overtakes the waiting book of the other, the two can be too far apart in time for a moment. The signal is then withdrawn as `stale_book` and returns as a new episode, although the opportunity never stopped.

The reasons are in [ADR 0060](../adr/0060-latest-state-slots.md), the details in the [lifecycle decision](../decisions/lifecycle.md#engine-host-and-publication-task-23).

## Publishing

The publisher never blocks the calculation. Its queue holds 1024 changes and drops the oldest first when NATS is slow or away. A loss is written to `signal_history_gaps` as a time interval, so history shows where it is incomplete.

Each message has an ID made of the episode and the revision. JetStream drops a repeated ID within two minutes.

## Ownership

One engine can own all partitions, or several engines share them through a partitions file. PostgreSQL holds who owns what.

- Each process start creates a new random *session*. Taking a partition raises its epoch.
- Before the first signal the owner publishes an *epoch marker*. Consumers ignore signals whose epoch is not the one of the last marker. A replaced engine can therefore still send, but nobody listens.
- An engine that cannot reach PostgreSQL continues for 60 seconds (`OWNERSHIP_GRACE`) and then stops everything it serves.
- The consumer role is a row like a partition, named `__consumers__`. The engine that holds it runs history and projection.

An operator moves a partition with `partitionctl handover`. There is no automatic failover to another engine. See [the flow](flows.md#partition-handover), [the states](state-machines.md#partition-ownership) and [the decision](../decisions/partitions.md).

## Consumers

History and projection each have a durable consumer in JetStream and take one message at a time, in order.

**History** updates the episode for every message. It stores the full event only when it matters: the first one, the withdrawal, a change between full and partial fill, a net profit that moved by at least 10 % or changed its sign, or when 5 seconds have passed since the last stored event. How long history is kept is in [limits](../reference/limits.md#retention).

**Projection** applies each message to Redis in one Lua script, which also gives it the next number of its view. It needs a Redis that stores nothing on disk and never evicts keys, and stops with an error otherwise ([ADR 0025](../adr/0025-volatile-redis-projection.md)).

A consumer that notices a missing message, or whose store is new, asks all engines to publish their current state again (`engine.refresh.v1`).

## Failure behaviour

| Failure | What happens |
| --- | --- |
| NATS away at start | The process tries for 10 seconds for each of its two connections, then it ends with an error |
| PostgreSQL away at start | The process does not start |
| PostgreSQL lost | Calculation continues for the grace period. History waits and continues where it stopped, as far as the stream still holds the messages |
| Redis lost | History continues. The projection retries. A restarted Redis is empty: the projection starts with a new epoch and asks for a refresh |
| NATS lost | No books arrive, so signals run out. Changes that cannot be sent are lost, and the interval is recorded as a gap. History and projection go on [soon after the return](data.md#after-a-reconnect-to-nats) |
| Engine stops normally | It stops calculating, drains its publisher and frees its rows, so the next process can take them |
| Engine dies | Its signals expire within `max_age_ms`. The same instance takes its rows again when it restarts |

`/ready` needs every owned partition to be started, a recent ownership poll and the configured probes. It answers 503 while PostgreSQL, Redis or NATS is away, and while [NATS refuses to let it listen](../operations/runbooks.md#nats-refuses-a-service).

## Main packages

| Package | Purpose |
| --- | --- |
| `internal/lifecycle` | Wiring, supervisor, consumers |
| `internal/enginehost` | Runs all engines of the process in one goroutine |
| `internal/engine`, `internal/pricing` | Episodes and money |
| `internal/topology` | Topology file, strictly decoded |
| `internal/partition` | Ownership rows, partitions file |
| `internal/signals`, `internal/signals/fenced` | Subjects, publisher, consumer loop, position and epoch check |
| `internal/history`, `internal/projection` | The two consumers |
