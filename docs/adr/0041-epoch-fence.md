# 0041. Fence old engines at the consumers with epoch markers

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

After a handover the old engine may still run and send messages for a while. Messages that it sent earlier can also arrive late. They must not change the state of the new owner. Such a barrier is called a **fence**.

## Options considered

- Check the owner when a message is published. Rejected: it breaks the subjects of the contract and the asynchronous publisher.
- Let each consumer read the epoch from PostgreSQL. Rejected: history and Redis would change over at different moments.
- Send the epoch as a message in the same stream. Chosen.

## Decision

- Before its first signal the owner confirms its ownership in PostgreSQL and publishes a marker, `signal.epoch.v1`.
- Only a marker can raise the epoch that a consumer has stored for a partition. A signal change counts only if it has exactly this epoch. Others are dropped and counted.
- A raised epoch closes the open episodes of the older one with the reason `market_unavailable`.
- History, the Redis projection and the notifier use the same rule.

## Consequences

- Good: all consumers change over at the same point of the stream.
- Good: an engine that was cut off cannot bring old signals back, even after a restart of Redis.
- Bad: consumers drop everything from engines without markers, so engines and consumers are upgraded together.

## Evidence

- [Partitions decision, "Engine runtime"](../decisions/partitions.md), design review in issue #30.
- [internal/signals/fence.go](../../internal/signals/fence.go), scenarios 5a and 5b of `make qa-coverage`, PR #73 and #74.
