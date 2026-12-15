# Calculation partitions and ownership (stage 8, #33)

Stage 8 lets several engine processes split the calculation. Each canonical asset is one partition (`signals.Partition` token). It is owned by one configured engine instance and served by at most one process at a time, under an ownership epoch that only increases. History and the projection then drop messages of a non-current epoch.

This document is delivered in parts:
- **PR B1 (this part):** the ownership store, its migration and the operator CLI.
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
| `arb.engine_sessions` | heartbeat per process session (128-bit random id), upserted on every poll; rows silent for over a day are pruned |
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
