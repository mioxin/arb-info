# 0058. Restore PostgreSQL only, within 4 hours and with at most 1 hour of loss

- Status: Accepted, not implemented yet (#47)
- Date: 2026-12-23

## Context

After the loss of a whole installation it must be clear what comes back and how long that takes.

## Options considered

The record names no alternative. The reason for the numbers was not recorded.

## Decision

- At most 1 hour of data may be lost (RPO, recovery point objective).
- At most 4 hours may pass until a logged-in client sees a fresh signal again (RTO, recovery time objective). Scripts may use 3 of them.
- PostgreSQL is restored from a backup and its archived log, which is to be written at least every 5 minutes.
- Redis, JetStream, the book archive of 24 hours and the metrics are not restored. Books are collected again.

## Consequences

- Good: only one store needs a backup.
- Bad: market series and the book archive from before the loss are gone.
- Bad: no backup or restore exists yet, and no restore was measured. The tool is not chosen.

## Evidence

- [Load targets, "Recovery"](../operations/targets.md), `recovery` in [qa/load/profile.yaml](../../qa/load/profile.yaml), issue #47, PR #92.
