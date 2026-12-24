# 0040. Assign assets to engines statically and move them by hand

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

One engine process has a limited speed. Several processes must share the assets, but two of them must never write signals for the same asset. The signals of one asset form a **partition**.

## Options considered

- Leases that expire and move by themselves. Rejected: a static assignment does not need them.
- A static assignment, with an operator who moves a partition. Chosen.

## Decision

- `PARTITIONS_FILE` maps each asset to an engine instance. PostgreSQL holds the current owner, the process that serves the partition and its **ownership epoch**, a number that only grows.
- The file only creates missing rows. A later change in it is reported but moves nothing.
- `partitionctl handover` moves a partition, `partitionctl bump` raises its epoch. Both are recorded.
- The epoch follows the clock of the PostgreSQL server, so it also grows after a restore from a backup.
- A new process of the same instance takes over the rows of the old one.

## Consequences

- Good: the owner of each asset is known and never changes by surprise.
- Bad: there is no automatic failover. The partitions of a dead engine wait for its restart or for the operator.
- Bad: engines need PostgreSQL to start.

## Evidence

- [Partitions decision](../decisions/partitions.md), design review in issue #30.
- [internal/partition](../../internal/partition/partition.go), [cmd/partitionctl](../../cmd/partitionctl), [migrations/00005_partitions.sql](../../migrations/00005_partitions.sql), PR #71 and #73.
