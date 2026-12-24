# Signal lifecycle, projection and history (stage 6)

Status: accepted for epic #22 (tasks #23, #24, #25) after an architect and critic design review. The review findings and their resolutions are recorded on issue #22.

## Scope

The engine already emits `signal.upsert.v1` and `signal.withdraw.v1` mutations in memory. This stage makes them durable and serves them to API clients through a recoverable projection.

```text
arbitrage-engine process                                              api replicas (read-only)
┌──────────────────────────────────────────────────────────┐
│ engine loop (books, sweep tick, refresh) ──▶ Publisher ──┼─▶ JetStream SIGNALS
│                                                          │       │
│ history consumer  ◀── durable "history" ─────────────────┼───────┤
│   └▶ PostgreSQL: events (sampled), episodes, gaps        │       │
│ projection consumer ◀── durable "projection" ────────────┼───────┘
│   └▶ Redis Lua: fence + state + cursor + log ────────────┼──▶ Mirror (snapshot + XREAD tail)
│   └▶ refresh request into the engine loop                │      └▶ REST /v1/signals, WS /v1/stream
└──────────────────────────────────────────────────────────┘
```

Out of scope: the book transport from `market-data` (since stage 8 an engine subscribes to `book.state.v1.<partition>` on NATS Core for each partition it serves, see [partitions.md](partitions.md)), the notifier consumer (stage 10), `GET /v1/history` (stage 10), the services' Prometheus metrics endpoints (stage 11 operations; stage 7 pushes only market series and archive counters, see `archive.md`). The plan card placed the projection consumer in `api`. It runs in `arbitrage-engine` instead: the plan starts with one engine process, spec §5.2 warns against sharing state through replicas on one queue, and the refresh becomes an in-process call. API replicas only read. Stage 8 keeps it there: several engine processes own partitions, and exactly one of them holds the consumer role (`__consumers__`, [partitions.md](partitions.md)).

## Libraries

| Need | Choice | Reason |
| --- | --- | --- |
| JetStream | `github.com/nats-io/nats.go` v1.56.0, package `jetstream` | Official client, Apache-2.0, actively released. Acknowledged async publish with a bounded pending window and stall wait, durable pull consumers with explicit ack, `Nats-Msg-Id` deduplication, and stream-sequence metadata per message. |
| PostgreSQL | `pgx/v5` (already pinned) + `sqlc` v1.31.1 generated code | The plan and spec §5.3 fix pgx + sqlc. sqlc runs from its digest-pinned container image in `make sqlc`; generated code is committed and CI fails when `make sqlc` changes it. sqlc does not enter `go.mod`. |
| Migrations | goose (already the Compose migrator) | Same tool and numbering as stage 2. |
| Redis | `go-redis/v9` (already pinned), Lua scripts, Redis Streams | One script commits fence, state, cursor, stream position and the log entry atomically; the log entry is the notification, so nothing is announced before its state commit. |

## Identity and subjects

- **Engine epoch.** The engine host generates a random epoch at every process start (`crypto/rand`, 64 bits hex); tests inject it. Every engine instance is identified by `(asset, preset, size)`; its episode prefix is `<epoch>.<asset partition>.<preset>.<size>` and the engine appends `<direction>-<ms>-<counter>`. `(episode_id, revision)` is therefore unique across engines, restarts and assets.
- **Subjects.** `signal.upsert.v1.<partition>` and `signal.withdraw.v1.<partition>`; the partition is the canonical base asset ID mapped to `[A-Za-z0-9_-]`.
- **Stream `SIGNALS`.** Captures both subject families; file storage, limits retention, `Discard: old`, duplicate window 2 min, `MaxAge` 1 h, `MaxBytes` 1 GiB. At the demo rate the effective window is set by whichever limit is reached first; stage 11 measures it.
- **Message ID.** `Nats-Msg-Id = <episode_id>/<revision>`.

## Engine host and publication (task #23)

- One goroutine owns all engine instances and serializes three inputs: book states (routed to every instance of the book's asset), a sweep ticker (withdrawal on silence, spec §3.3) and refresh requests. A refresh re-evaluates every direction (`Engine.Refresh`) and republishes active signals as new revisions.
- **Books wait in slots, not in a queue** (stage 11, `internal/enginehost/input.go`). A newer state of a market replaces the one that still waits, before it is priced, so an overload gives fewer updates instead of late ones. Spec §5.2 allows this because a book state is complete and versioned. At most two states wait per market: the latest and, applied before it, the first invalid one. An episode therefore never continues across an invalid book. A change of epoch alone is not kept: the engine replaces the whole book and does nothing else with the epoch (`TestBookEpochAloneChangesNoResult`), and a collector that reconnects publishes an invalid state first, which is kept. Markets are served in turn, one state each. No event is lost, because episodes and revisions exist only after pricing. But an engine that falls behind can miss a short time without profit between two merged states, and the episode then looks continuous. The reverse happens too: when a state overtakes the waiting state of the other leg, the legs can be further apart than `max_leg_difference_ms` for a moment, although the opportunity never stopped. The signal is then withdrawn as `stale_book` and returns as a new episode, which can alert again once the rule's `min_interval_s` has passed.
- `Publisher` keeps a bounded queue; when it is full the **oldest** queued mutation is dropped so the freshest state wins. One goroutine sends with `PublishMsgAsync`; `WithPublishAsyncMaxPending` bounds unacknowledged messages, `WithStallWait` bounds the wait for that window (`ErrTooManyStalledMsgs` counts as a failure), and a separate goroutine checks every `PubAckFuture`. The publisher connection disables the client reconnect buffer (`ReconnectBufSize(-1)`), so an outage fails fast instead of replaying stale messages later.
- Failures are not retried: a later revision supersedes the lost one and the signal's `expires_at_ms` bounds its visibility. The publisher reports failure intervals (first and last failure time, count) to the history writer, which stores them as `publish` gaps.

## History (task #24)

The `history` durable consumer (explicit ack, `AckWait` 30 s, `MaxAckPending` 1, `MaxDeliver` -1) runs in `arbitrage-engine`. `MaxAckPending` is 1 because with more messages in flight JetStream redelivers an unacknowledged message after newer ones: the stream-sequence check below would record the newer message as a false gap and skip the redelivery as a duplicate (`make qa-lifecycle` found this in the crash-before-ack scenario). One pending message keeps delivery in stream order and costs one round trip per message, enough for the demo rate; stage 8 partitions the consumers when the rate grows. Per message, one transaction:

1. Lock or create the episode row and move its summary forward only: `last_revision`, `last_seen_ms`, `expires_at_ms`, and the withdrawal time and reason. An older or repeated revision changes nothing.
2. Insert the event (`ON CONFLICT (episode_id, revision) DO NOTHING`) when it is **material**: the first event the history sees for the episode, a withdrawal, a changed `fill`, a net profit that moved by at least 10 % relative to the last stored revision or changed sign, or at least 5 s since the last stored revision. Thresholds are configuration. The stored payload carries both legs' source levels and cash flows, so a stored revision is reproducible after the 24 h L2 retention.
3. If the message's stream sequence is not the previous one plus one, insert a `stream` gap with the missing sequence range (messages discarded by stream limits or lost on the broker).

The consumer acks after commit. A decoding or constraint error is terminal (`Term`, logged); an infrastructure error is retried in place with exponential backoff while `InProgress` extends the ack deadline, so a later message never overtakes a failing one (the offset check depends on that order). Revision numbers in `signal_events` skip by design (sampling); completeness comes from the gap table: `publish` intervals from the publisher and `stream` ranges from the consumer. An episode without a withdrawal whose `expires_at_ms` has passed reads as `expired`. A timer deletes episodes, events and gaps older than 7 days in bounded batches. It was 30 days until stage 11 measured what a day takes ([capacity.md](../operations/capacity.md#storage)).

## Projection (task #24)

The `projection` durable consumer runs in `arbitrage-engine` with the same ack settings. Redis keys share the hash tag `{sig}`. One Lua script applies a mutation:

- **Epoch.** The script refuses to run without an epoch key. The writer creates the epoch at start with `SET NX` and a random value passed from Go. Redis runs without persistence (`--save "" --appendonly no`, `maxmemory-policy noeviction`), and the writer asserts this at start: every Redis restart therefore empties the projection and produces a new epoch. A restored snapshot could otherwise rewind cursors under an unchanged epoch.
- **Fence.** `rev:<episode>` holds the highest applied revision, refreshed on every write with a TTL of twice the stream `MaxAge`. A redelivered or older revision, including an upsert after a withdrawal, is a no-op.
- **State.** `active` hash (episode → signal JSON) and `expiry` sorted set. A withdrawal of an episode that is not active only raises the fence.
- **View and cursor.** A signal belongs to exactly one view `<preset_version>|<canonical requested_quote>`; `cursors` holds one contiguous cursor per view, as the contract requires per authorized view.
- **Log.** A stream entry with explicit ID `<gseq>-0` (global counter) carrying the epoch, view, view cursor and change JSON, trimmed to about 10,000 entries.
- **Stream position.** The script stores the last applied JetStream stream sequence. A discontinuity, or a newly created epoch, makes the writer request an engine refresh: the replay window is not available, so the engine republishes its active signals.
- **Pruning.** A timer removes active entries past their expiry without a log entry: clients already hide signals past the inclusive expiry. Fences stay until their TTL.
- **Maintenance.** The same one-second timer re-runs the epoch check, so a Redis that restarts while no event arrives gets a new epoch and an engine refresh without waiting for market activity.

## API synchronization (task #25)

Each API replica runs one `Mirror`:

1. Load the snapshot atomically with a read-only script: epoch, `gseq`, view cursors, active signals. Without an epoch the mirror is not ready and `/ready` fails.
2. Tail the log with `XREAD BLOCK` from `<gseq>-0`. The next entry must be `gseq+1` within the same epoch. A skipped entry, an epoch change, or any Redis error triggers a fresh snapshot.
3. Serve `GET /v1/signals?preset_version=&requested_quote=` for one view. Absent parameters select the configured default preset and size (stage 9 replaces them with per-user defaults); an unknown preset or size returns 400. The allowed set comes from the same preset configuration as the engines. Expired signals are filtered on every read.
4. A WebSocket subscriber attaches under the mirror lock, receives its view snapshot and then only its view's changes, in cursor order. After a resynchronization every subscriber receives a replacement snapshot. A subscriber whose bounded buffer overflows is disconnected and receives a fresh snapshot when it reconnects.

The slice stand keeps its in-memory store; it implements the same view, cursor and fence behaviour and runs the same behaviour table as the Redis store.

## Verification: `make qa-lifecycle`

`qa/lifecycle/compose.yaml` starts NATS, PostgreSQL with migrations, and Redis without persistence on fixed loopback ports chosen per run; `cmd/lifecycle-verify` runs the real `arbitrage-engine` and `api` binaries, publishes books on `book.state.v1.<partition>`, and restarts containers through Compose. The harness generates synthetic books stamped with the current wall time, paced in real time, so the production expiry rules apply unchanged. It checks:

- **crash before ack**: a test hook stops a consumer after its commit and before its ack. The message is redelivered, and history and projection hold one record per key.
- **duplicates**: republishing the same `(episode_id, revision)` is deduplicated by JetStream. A forced redelivery is a no-op in PostgreSQL and Redis.
- **lost last notification**: a client that drops the last change converges through the REST snapshot cursor.
- **Redis restart**: the mirror and the writer detect the new epoch, the refresh restores the active signals, and clients receive replacement snapshots.
- **stale-signal fencing**: an older revision, or an upsert after a withdrawal, never resurrects a signal.
- **concurrent snapshot and delta**: changes made while the snapshot is being taken reach the client exactly once and in order.
- **broker outage**: NATS is stopped, the signals expire at `expires_at_ms`, and history records a `publish` gap.
- **presets**: two clients with different presets and sizes receive their own lists and cursors, and an unknown size returns 400.

Evidence goes to `.omo/evidence/qa-lifecycle/`: the revision, inputs, and the expected and observed result of each scenario.

## Review outcome and known limits

The pre-push review (critic and architect subagents) found and this change fixed:

- **Stream reset.** A recreated `SIGNALS` stream restarts at sequence 1. Only the current position counts as a redelivery; a lower sequence resets the stored position, applies the event (fences and the forward-only summary keep it idempotent), and makes the projection request a refresh.
- **Retention.** Pruning repeats its batches until each table is clean and runs every ten minutes.
- **Shutdown.** The publisher sends the mutations still queued, waits for their acknowledgments within the drain budget, and the open publish gap is written to history before the engine exits.
- **Redis at start.** The projection writer checks Redis inside its run path and retries connection errors, so publication and history work while Redis is down. A persistent or evicting Redis stays a fatal deployment error.
- **Acks.** Consumers wait for the server to confirm each ack (`DoubleAck`), so a lost ack does not stall a consumer for the whole `AckWait`.
- **Stream clients.** Each WebSocket frame write has a timeout, so a client that stops reading cannot pin a handler.
- **Partitions.** Two assets that map to the same subject partition are rejected when the topology loads.
- **Visibility.** Until the services export Prometheus metrics (stage 11), the engine logs publisher counters, merged and late book states and both consumers' backlogs every 30 s, at warning level when a backlog exceeds 100 messages.

Known limits, accepted for the demo:

- **Engine processes.** Since stage 8 several processes split the partitions under PostgreSQL ownership, and a second process of the same instance takes its rows over instead of duplicating signals. Assignment is static: a dead instance's partitions wait for its restart or a handover ([partitions.md](partitions.md)).
- **Redis permissions.** `CheckVolatile` needs `CONFIG GET` (ACL `+config|get`). Managed Redis services that disable `CONFIG` are not supported.
- **Crash during an outage.** A publish gap that is still open when the process is killed is lost; the gap table then under-reports that interval.
- **Throughput.** One message in flight per consumer, and the history summary is updated for every mutation. Recovery after a long Redis outage replays the backlog before the refresh. Stage 8 keeps one consumer host for all partitions (`make qa-coverage` records its rates); per-partition consumers and measured production rates follow in stage 11.
