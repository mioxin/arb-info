# Calculation partitions and ownership (stage 8, #33)

Stage 8 lets several engine processes split the calculation. Each canonical asset is one partition (`signals.Partition` token). It is owned by one configured engine instance and served by at most one process at a time, under an ownership epoch that only increases. History and the projection then drop messages of a non-current epoch.

This document is delivered in parts:
- **PR B1:** the ownership store, its migration and the operator CLI.
- **PR B2:** the engine runtime (claim, serve, grace self-fence, consumer role) and the epoch fence in history and Redis.
- **PR B3:** `make qa-coverage`, the operating notes below and the review outcome.

## Static assignment

`PARTITIONS_FILE` (demo: `deploy/partitions/demo.json`) maps every topology asset to an engine instance, and names the instance that hosts the history/projection consumers:

```json
{"consumers": "engine-a", "assets": {"synthetic:BTC": "engine-a"}}
```

- The reserved row `__consumers__` stands for the consumer role. No asset may map to that token.
- Two assets whose tokens collide are rejected.
- A topology asset missing from the file is a start error, because it would never be calculated.

Seeding creates the missing rows only. A changed file never moves an existing owner (that is a handover). It is only reported, with every differing row, in the log and on the engine status. Assignment is static by design: there are no leases and no automatic failover.

Collection is static as well. Within one deployment's feeds files, a venue market appears in one file only, which a Go test checks (`deploy/feeds/*.json` and, separately, `qa/coverage/feeds-*.json`). Detecting duplicate collection writers at runtime is deferred to stage 11.

## Store (`migrations/00005_partitions.sql`, `internal/partition`)

| Table | Purpose |
| --- | --- |
| `arb.partition_assignments` | one row per partition token and `__consumers__`: `owner` (instance name), `session` (the serving process, NULL while none), `epoch` |
| `arb.engine_sessions` | heartbeat per process session (128-bit random id), upserted on every poll with `pulling` (B2, migration 00006); rows silent for over a day are pruned |
| `arb.partition_handovers` | append-only audit of handovers and bumps, with the database role that made each (`recorded_by`). Since migration 00009 only `arb_operator`, the role of `partitionctl`, can add rows, and it cannot set `recorded_by`; no engine can write here. The engine role of `make qa-coverage`, `arb_engine_b`, is a member of `arb_app`, so the same rules hold for it |
| `arb.signal_partition_epochs` | the epoch history is fenced to per partition, with fenced counters (used by B2) |
| `arb.signal_episodes.owner_epoch` | the epoch an episode was opened under, NULL for earlier releases (used by B2) |

The partial index `signal_episodes_open_by_partition (partition, expires_at_ms) WHERE withdrawn_at_ms IS NULL` serves the raise-close in B2. It is built inside the migration transaction and blocks history writes while it builds. Episodes are pruned after 7 days, so the build is short, and the history consumer only stalls meanwhile.

**Epochs follow the PostgreSQL clock.** Every claim, adoption, handover and bump sets `epoch = GREATEST(epoch + 1, PG clock in ms)`. Epochs therefore never decrease, and a database restored from a backup still hands out epochs above everything issued since. Only the PostgreSQL host's clock matters. The CHECK bounds epochs to `1..999999999999999`, below 2^53-1, so a JSON reader keeps them exact.

**What the database enforces.** An engine (`arb_app`) cannot change the owner of an existing row or delete a row. The rest is a rule of the queries, not of the rights, because PostgreSQL does not know which instance a connection belongs to. An engine that was taken over could set the session and the epoch of any partition, also to a lower epoch or to the maximum, which blocks `partitionctl`; choose the owner of a partition that has no row yet; and write a heartbeat for any instance. The consequences and the repair are in `db/privileges.md`.

Operations:

| Operation | Rule |
| --- | --- |
| Claim (process start) | takes each row owned by the instance, also from an older process of the same name, and reports the replaced foreign session (none when the row was free, or a retried claim of the same session). The engine records its heartbeat before its first claim |
| Adopt (each poll) | takes an owned row only while no session serves it, so a live foreign session is never displaced |
| Confirm | `session` and `epoch` still match: the synchronous check before every epoch marker |
| Release | frees only the rows of the given session; a no-op when a newer process took them over |
| Handover | one transaction moves the owner, clears the session, raises the epoch and writes the audit row. Refused when `from` is not the owner, when the target is empty or equals `from` (use bump), and, unless `-force`, when the target instance has not polled in the last 5 s. The liveness check is advisory and runs before the transaction |
| Bump | raises the epoch and clears the session, so the owner re-adopts above a stuck fence |

## Engine runtime (B2, `internal/lifecycle`)

Configuration: `ENGINE_INSTANCE` names the process in the rows; `PARTITIONS_FILE` assigns the work. Without the file one instance (`engine` by default) owns every asset and the consumer role, so single-engine deployments (qa-lifecycle, qa-smoke) behave as before.

The topology compares every pair of an asset's venues (two or more venues per asset); each pair, preset and size is one engine. The episode prefix `<epoch>.<partition>.<preset>.<size>` starts with the ownership epoch, so it is unique per acquisition.

**Supervisor** (one goroutine, poll every 1 s, every query bounded by 1 s):
1. Read the instance's rows. A poll whose read fails writes no heartbeat and counts against the grace. The very first heartbeat precedes any claim, so a session that serves a row always has one.
2. Serve rule: a held row is kept only while it names this session at the served epoch; any mismatch stops it at once. Rows are taken by claim until one poll claimed them all (also from an older process of the same name), afterwards by adopt (free rows) or by a new claim of rows still naming this session (after a self-fence).
3. Start what is held and not started. A partition: confirm ownership, publish `signal.epoch.v1.<p>` synchronously (5 s timeout, message ID `epoch/<p>/<E>/<at_ms>`), start fresh engines (empty books, so the first re-announced book of every venue is applied), subscribe `book.state.v1.<p>`. A failure leaves the row held and unstarted; the next poll retries at the same epoch.
4. Heartbeat last, with `pulling`: whether this process's consumers pull after the serve rule ran. Then renew the consumer lease.
5. Readiness: after the first full claim, while every held row is started and the last successful poll is within the grace.

**Refresh** (`engine.refresh.v1` on NATS Core, at most one broadcast per process every 2 s, a request inside the window sent at its end, broadcast by the history writer on a stream gap or a dropped newer-epoch mutation and by the projection writer on a stream gap or a new projection epoch; plus each engine's own 1 s watch of the projection head; the coalescing broadcaster is `signals.Refresher`): for every started partition, confirm ownership, re-publish the marker with a new `at_ms`, then republish the active signals. A process that cannot confirm never re-asserts.

**Leftover race.** A handover can commit between the confirmation and the marker publish. The old owner's marker then lands at epoch E; the new owner's marker E' > E, published right after its own claim, raises over it and closes the E episodes. The window is one confirmation round trip plus one publish.

**Grace self-fence** (`OWNERSHIP_GRACE`, default 60 s, a reversible team default): after the grace without a successful poll the engine stops every partition and the consumers and turns unready; when PostgreSQL returns it claims its rows again under new epochs. An engine cannot tell "only I am cut off" from "everyone is", so a PostgreSQL outage longer than the grace stops all signals: a recorded deviation from spec §4.2 in favour of never having two writers. Seeding and the first claim also need PostgreSQL at start, for the same reason.

**Consumer role.** `__consumers__` follows the same rules without a marker. Two processes must never pull at once, so taking the role waits until the session that may still pull has stopped. That session is the oldest one not yet proven stopped, kept in `partition_assignments.previous_session`: a claim, adoption, handover or bump keeps it when set and otherwise records the session it displaces; only the holder that proved it stopped clears it. A taker that leaves or is displaced while still waiting therefore passes the wait on instead of ending it. Both rules compare database times only:
- it wrote a heartbeat after the claim with `pulling = false`. Its heartbeat follows its serve rule, and every later poll reads the taken row, so it never starts again;
- it has been silent for grace + `AckWait/3` + one poll. Its pull runs under a lease of the grace from the start of its last successful poll, enforced by a timer independent of its supervisor loop, and the last attempt ends within `AckWait/3`.
A session without a heartbeat (pruned after a day of silence) needs no wait; a first start or a clean release (no previous session) starts the consumers at once. A stopped pull hands its in-flight message back (`Nak`) and acknowledges a committed one even while stopping, so the next holder does not wait a full `AckWait` for a redelivery.

`MaxAckPending = 1` and the stream-sequence deduplication of history (under the offset row lock) and Redis (in the Lua script) stay as the safety net; the handoff rule is the primary guarantee.

**Rollouts.** A process that ends normally writes a final heartbeat with `pulling = false` after stopping, so a replacement that already took the role starts at once. Two processes of one instance may overlap during a rolling update: the later one claims every row, the earlier one sees the mismatch at its next poll.

**Consumer fence** (history, Redis and the in-memory projection apply one rule, `signals.FenceEpoch`): only a marker creates or raises a partition's stored epoch; a mutation is applied only under exactly that epoch and dropped (counted as `epoch_fenced`) otherwise. A raise closes every open episode of the partition from an older epoch that has not expired at the marker's `at_ms`, with the same withdrawal (`signals.CloseWithdrawal`, reason `market_unavailable`) in history events and the Redis log. Exception to the one-to-one parity: when the consumers lag so far that the projection's expiry prune already removed an episode whose expiry is at or after `at_ms`, history still closes it and has one withdrawal more than the Redis log. Clients see nothing, because the signal had expired. A PostgreSQL-backed consumer runs the stream position, the gap and recreated-stream rules and this fence in one transaction through `internal/signals/fenced` (history today, the stage 10 notifier next).

**Shutdown (SIGTERM):** the engines and consumers stop, the publisher drains, the publish gap is recorded, then the session's rows are freed (a no-op for rows a newer process took). No withdrawals are published: signals expire, and the next marker closes them.

`GET /v1/partitions` (unauthenticated, on the engine's internal service port next to `/health` and `/ready`; never exposed outside the cluster network) returns the held rows with their epochs, the session prefix, the readiness and fence state, the last successful poll and the file/row differences.

## Design notes

**One consumer host (spec §5.2).** History and the projection stay single durables with one message in flight, pulled by the one process that holds `__consumers__`. Spec §5.2 warns against replicas sharing state through one queue: competing pullers would let an engine with a broken store hold the single ack slot, and a late ack allows two messages in flight. Per-partition filtered durables would break the contiguous stream-sequence checks of history and Redis. An explicitly assigned, session-bound role keeps exact stream order. Its cost: while the host is down or self-fenced, history and the projection pause for every partition (JetStream keeps up to 1 h / 1 GiB, calculation continues, Redis signals expire). Per-partition consumers are revisited in stage 11.

**Deviations from spec §4.2** (dependencies degrade, they do not stop the service):
- the grace self-fence stops calculation and the consumers after `OWNERSHIP_GRACE` without PostgreSQL;
- seeding and the first claim need PostgreSQL at start.
Both trade availability for never having two writers of a partition.

**Upgrades are all at once.** A stage 8 consumer drops every mutation of an older engine (epoch 0, `docs/contracts/v1/README.md`), so engines and consumers are upgraded together.

**`engine.refresh.v1`** is NATS Core traffic. The engines and the notifier may publish it, nobody else ([rights](../architecture/data.md#who-may-do-what-in-nats)): the notifier is a consumer too and reports its own gaps. Its cost is bounded by coalescing (one broadcast per process every 2 s; the supervisor runs one refresh at a time) and by the ownership confirmation before every re-assertion.

**`market_unavailable` for raise closes.** The withdrawal a raise writes reuses the existing contract reason instead of a new handover reason, so clients see an ordinary withdrawal and the client contracts do not change.

**QA hook `QA_DELAY_PARTITION=<partition>:<duration>`.** The engine hands that partition's mutations to the publisher late (`enginehost.DelayPartition`), and warns at start. Only `make qa-coverage` sets it, to land old-epoch messages after a handover; never set it in production.

## Operator CLI

`partitionctl` uses `POSTGRES_DSN`, the login of `arb_operator` (`operator.env` in Compose). No engine has this login:

```
partitionctl list
partitionctl handover [-force] <partition> <from> <to>
partitionctl bump <partition>
```

## Rollback to a release before stage 8

1. Stop publishing: stop every engine that does not hold the consumer role, and stop market-data. The consumer host then publishes only the `stale_book` withdrawals of its own partitions, within `max_age_ms` plus one sweep.
2. Let the consumers drain: wait until both durables show zero pending and zero ack-pending (`nats consumer info SIGNALS history`, then `projection`), so no marker is left unconsumed; then stop the consumer host. `nats` is the [tool of the runbooks](../operations/runbooks.md#commands-for-nats).
3. Purge the markers: `nats stream purge SIGNALS --subject 'signal.epoch.v1.>'`.
4. `goose down-to 4`: rolls back 00006, then 00005.
5. Deploy the previous release with one engine; its `EnsureStream` and `CreateOrUpdateConsumer` reset the subjects and filters.
6. Restart Redis to drop the `{sig}:pepoch` keys.

Effects: stage 8 history rows keep decimal epochs (a text column, harmless); the old binary draws random hex epochs again; the purge leaves holes in the stream sequence, which the old binary records once as `stream` gaps (history) and a refresh (projection) — expected. Market-data restarts on either release (its rollback is independent): new-format archive segments are `unsupported_format` for an older `l2-replay` until they age out after 24 h.

## Verification

`internal/partition` integration tests run against a migrated PostgreSQL (`ARB_TEST_ENGINE_DSN`, `ARB_TEST_OPERATOR_DSN` and `ARB_TEST_POSTGRES_ADMIN_DSN`; part of `make qa-lifecycle`). They cover:
- idempotent seeding and reporting a changed file;
- epochs at or above the PG clock that never decrease, also from an epoch already ahead of the clock;
- the handover guards (wrong owner, silent target, `-force`), and `recorded_by` naming the operator role;
- an engine refused a handover and a bump, and the repair of an epoch at the maximum;
- exactly one winner among concurrent handovers;
- two processes of one name never sharing a row (confirm, adopt and release);
- heartbeat ages and pruning;
- concurrent same-name claims forming one chain with exactly one confirming session;
- the append-only audit.

`deploy/compose/check-migrations.sh` rolls the newest migration back and re-applies it over an existing episode row.

`make qa-coverage` (`qa/coverage`, `cmd/coverage-verify`, CI job Stage 8) runs the real binaries against a disposable NATS, PostgreSQL, Redis and object store: four market-data processes (one per venue format, ten synthetic assets each with venue mids 2 % apart, so every pair keeps an opportunity, plus a ghost asset whose okx market is never fed), engine-a (consumer host, delays one partition with the QA hook) and engine-b (its own database role, `qa/coverage/roles.sql`), two API replicas, `OWNERSHIP_GRACE=15s`. Each scenario fails the run on a violation; evidence (report, capacity curve, timestamped process logs) goes to `.omo/evidence/qa-coverage/`.

| # | Scenario | Checked |
| --- | --- | --- |
| 1 | coverage | every fed market ready; each format recovers from a synthetic reconnect and a gap; all 60 venue pairs signal |
| 2, 3 | venues down | stopping binance and bybit withdraws their episodes within `max_age_ms` + sweep while okx/bitget keeps revising; stopping okx too leaves no signal |
| 4 | missing and expired books | the ghost pair never opens an episode; silent books end in `stale_book` (`invalid_book` only where a leg turned invalid first) |
| 5a | reordered handover | engine-a's delayed old-epoch messages land after engine-b's first mutation and are fenced (history's `last_fenced_seq` is past the raising marker); no unexpired engine-a episode in Redis or either API after the raise; close rows equal the withdraw log entries; history equals Redis; engine-a stays ready |
| 5b | zombie and Redis restart | engine-b is cut off (`NOLOGIN`, backends ended), its partition is handed to engine-a, and once both APIs serve the raise Redis restarts: under the new projection epoch no zombie episode in the log or either API while the zombie still publishes; engine-a's signals return; engine-b self-fences within the grace and re-claims the rest after the restore; history equals Redis |
| 7 | healthy partitions | partitions not moved, on an engine with its store, publish an upsert at least every 3 s during 5a, 5b and 9 |
| 8 | API replicas | each replica's REST snapshot equals the other replica's stream state at the same epoch and cursor |
| 9 | ownership store lost | engine-b keeps reaching Redis within the grace, then self-fences and goes quiet; after the restore it re-claims under higher epochs and resumes |
| 10a, 10b | same-name starts | a second engine-b takes every row and the first releases within 2 s, no epoch published by both; a second engine-a takes the consumer role with exactly one puller at a time, no rewind or gap log, no new stream gap row, contiguous view cursors |
| 11 | capacity | projection backlog above 100 for at most 10 s; msgs/s per consumer, markers per hour, mutations per book state, the pair expansion from the topology and the backlog curve are recorded |
| — | observer complete | the harness's own bus subscriptions dropped nothing (slow-consumer errors fail the run) |

Scenario 10b asserts the implemented handoff rather than a fixed wait: in the stamped logs, the first process's `row released partition=__consumers__` comes before the second's `consumer role acquired`, which follows its `displaced consumer session stopped`. Scenario 7 excludes the moved, the zombied and the ghost partition, and the cut-off engine's partitions, which stop by design.

## Review outcome

The design of epic #30 was reviewed in three rounds. Round 2 made the marker the only source of a stored epoch, restricted the raise-close to unexpired episodes, bound the consumer role to a session, and redesigned the zombie scenario. Round 3 required a synchronous ownership confirmation before every marker, session-keyed heartbeats, history-requested refreshes, draining before rollback and the mandatory history/Redis parity. In B2 the fixed consumer handoff wait became the `pulling` heartbeat flag with `previous_session` (above). `OWNERSHIP_GRACE` (60 s) stays a reversible team default the owner may change per deployment.
