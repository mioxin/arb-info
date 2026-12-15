# Calculation partitions and ownership (stage 8, #33)

Stage 8 lets several engine processes split the calculation. Each canonical asset is one partition (`signals.Partition` token). It is owned by one configured engine instance and served by at most one process at a time, under an ownership epoch that only increases. History and the projection then drop messages of a non-current epoch.

This document is delivered in parts:
- **PR B1:** the ownership store, its migration and the operator CLI.
- **PR B2:** the engine runtime (claim, serve, grace self-fence, consumer role) and the epoch fence in history and Redis.
- **PR B3:** `make qa-coverage`.

## Static assignment

`PARTITIONS_FILE` (demo: `deploy/partitions/demo.json`) maps every topology asset to an engine instance, and names the instance that hosts the history/projection consumers:

```json
{"consumers": "engine-a", "assets": {"synthetic:BTC": "engine-a"}}
```

- The reserved row `__consumers__` stands for the consumer role. No asset may map to that token.
- Two assets whose tokens collide are rejected.
- A topology asset missing from the file is a start error, because it would never be calculated.

Seeding creates the missing rows only. A changed file never moves an existing owner (that is a handover). It is only reported, with every differing row, in the log and on the engine status. Assignment is static by design: there are no leases and no automatic failover.

Collection is static as well. Within one deployment's feeds files, a venue market appears in one file only, which a Go test checks. Detecting duplicate collection writers at runtime is deferred to stage 11.

## Store (`migrations/00005_partitions.sql`, `internal/partition`)

| Table | Purpose |
| --- | --- |
| `arb.partition_assignments` | one row per partition token and `__consumers__`: `owner` (instance name), `session` (the serving process, NULL while none), `epoch` |
| `arb.engine_sessions` | heartbeat per process session (128-bit random id), upserted on every poll with `pulling` (B2, migration 00006); rows silent for over a day are pruned |
| `arb.partition_handovers` | append-only audit of handovers and bumps, with the database role that made each (`recorded_by`); the application role cannot update or delete it. Per-engine QA roles must be members of `arb_app` so the same rule holds for them |
| `arb.signal_partition_epochs` | the epoch history is fenced to per partition, with fenced counters (used by B2) |
| `arb.signal_episodes.owner_epoch` | the epoch an episode was opened under, NULL for earlier releases (used by B2) |

The partial index `signal_episodes_open_by_partition (partition, expires_at_ms) WHERE withdrawn_at_ms IS NULL` serves the raise-close in B2. It is built inside the migration transaction and blocks history writes while it builds. Episodes are pruned after 30 days, so the build is short, and the history consumer only stalls meanwhile.

**Epochs follow the PostgreSQL clock.** Every claim, adoption, handover and bump sets `epoch = GREATEST(epoch + 1, PG clock in ms)`. Epochs therefore never decrease, and a database restored from a backup still hands out epochs above everything issued since. Only the PostgreSQL host's clock matters. The CHECK bounds epochs to `1..999999999999999`, below 2^53-1, so a JSON reader keeps them exact.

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

**Refresh** (`engine.refresh.v1` on NATS Core, at most one broadcast per process every 2 s, a request inside the window sent at its end, broadcast by the history writer on a stream gap or a dropped newer-epoch mutation and by the projection writer on a stream gap or a new projection epoch; plus each engine's own 1 s watch of the projection head): for every started partition, confirm ownership, re-publish the marker with a new `at_ms`, then republish the active signals. A process that cannot confirm never re-asserts.

**Leftover race.** A handover can commit between the confirmation and the marker publish. The old owner's marker then lands at epoch E; the new owner's marker E' > E, published right after its own claim, raises over it and closes the E episodes. The window is one confirmation round trip plus one publish.

**Grace self-fence** (`OWNERSHIP_GRACE`, default 60 s, a reversible team default): after the grace without a successful poll the engine stops every partition and the consumers and turns unready; when PostgreSQL returns it claims its rows again under new epochs. An engine cannot tell "only I am cut off" from "everyone is", so a PostgreSQL outage longer than the grace stops all signals: a recorded deviation from spec §4.2 in favour of never having two writers. Seeding and the first claim also need PostgreSQL at start, for the same reason.

**Consumer role.** `__consumers__` follows the same rules without a marker. Two processes must never pull at once, so taking the role waits until the session that may still pull has stopped. That session is the oldest one not yet proven stopped, kept in `partition_assignments.previous_session`: a claim, adoption, handover or bump keeps it when set and otherwise records the session it displaces; only the holder that proved it stopped clears it. A taker that leaves or is displaced while still waiting therefore passes the wait on instead of ending it. Both rules compare database times only:
- it wrote a heartbeat after the claim with `pulling = false`. Its heartbeat follows its serve rule, and every later poll reads the taken row, so it never starts again;
- it has been silent for grace + `AckWait/3` + one poll. Its pull runs under a lease of the grace from the start of its last successful poll, enforced by a timer independent of its supervisor loop, and the last attempt ends within `AckWait/3`.
A session without a heartbeat (pruned after a day of silence) needs no wait; a first start or a clean release (no previous session) starts the consumers at once. A stopped pull hands its in-flight message back (`Nak`) and acknowledges a committed one even while stopping, so the next holder does not wait a full `AckWait` for a redelivery.

`MaxAckPending = 1` and the stream-sequence deduplication of history (under the offset row lock) and Redis (in the Lua script) stay as the safety net; the handoff rule is the primary guarantee.

**Rollouts.** A process that ends normally writes a final heartbeat with `pulling = false` after stopping, so a replacement that already took the role starts at once. Two processes of one instance may overlap during a rolling update: the later one claims every row, the earlier one sees the mismatch at its next poll.

**Consumer fence** (history, Redis and the in-memory projection apply one rule, `signals.FenceEpoch`): only a marker creates or raises a partition's stored epoch; a mutation is applied only under exactly that epoch and dropped (counted as `epoch_fenced`) otherwise. A raise closes every open episode of the partition from an older epoch that has not expired at the marker's `at_ms`, with the same withdrawal (`signals.CloseWithdrawal`, reason `market_unavailable`) in history events and the Redis log. Exception to the one-to-one parity: when the consumers lag so far that the projection's expiry prune already removed an episode whose expiry is at or after `at_ms`, history still closes it and has one withdrawal more than the Redis log. Clients see nothing, because the signal had expired.

**Shutdown (SIGTERM):** the engines and consumers stop, the publisher drains, the publish gap is recorded, then the session's rows are freed (a no-op for rows a newer process took). No withdrawals are published: signals expire, and the next marker closes them.

`GET /v1/partitions` (unauthenticated, on the engine's internal service port next to `/health` and `/ready`; never exposed outside the cluster network) returns the held rows with their epochs, the session prefix, the readiness and fence state, the last successful poll and the file/row differences.

## Operator CLI

`partitionctl` uses `POSTGRES_DSN`:

```
partitionctl list
partitionctl handover [-force] <partition> <from> <to>
partitionctl bump <partition>
```

## Verification

`internal/partition` integration tests run against a migrated PostgreSQL (`ARB_TEST_POSTGRES_DSN`; part of `make qa-lifecycle`). They cover:
- idempotent seeding and reporting a changed file;
- epochs at or above the PG clock that never decrease, also from an epoch already ahead of the clock;
- the handover guards (wrong owner, silent target, `-force`);
- exactly one winner among concurrent handovers;
- two processes of one name never sharing a row (confirm, adopt and release);
- heartbeat ages and pruning;
- concurrent same-name claims forming one chain with exactly one confirming session;
- the append-only audit.

`deploy/compose/check-migrations.sh` rolls the newest migration back and re-applies it over an existing episode row.
