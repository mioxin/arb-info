# 0043. Run history and the projection in one engine process

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

History and the Redis projection read the signal stream in exact order ([0026](0026-stored-stream-offset.md)). With several engine processes it must be clear which one reads.

## Options considered

- All engines pull from the same consumer. Rejected: one engine with a broken store could block all partitions.
- One consumer per partition. Rejected: the numbers of the stream would then have holes, and real losses could not be seen.
- One process with an assigned role. Chosen.

## Decision

- The role is a row like a partition, named `__consumers__`. The partitions file names the instance that holds it.
- A new holder waits until the previous process has proven that it stopped, or has been silent long enough that it must have stopped.

## Consequences

- Good: exact order, and never two readers at once.
- Bad: while this process is down, history and the projection stand still for all partitions. JetStream keeps the messages within its limits.
- Bad: the speed of one reader limits the whole system. Readers per partition were left for later, and [0059](0059-accept-two-updates-per-second.md) postpones faster consumers in general.

## Evidence

- [Partitions decision, "Consumer role" and "Design notes"](../decisions/partitions.md), design review in issue #30.
- [migrations](../../migrations) (00006), scenario 10b of `make qa-coverage`, PR #73.
