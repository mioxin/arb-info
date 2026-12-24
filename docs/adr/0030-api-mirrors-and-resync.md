# 0030. Let every API replica mirror the projection

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

Several API replicas serve the same signals. Each client must get a complete list and then every change in order.

## Options considered

- Let the API replicas consume the signal stream together. Rejected: replicas that share one queue each see only a part of the messages.
- Let one consumer write to Redis, and let every replica read all of it. Chosen.

## Decision

- Each replica loads a snapshot from Redis and then follows the change log. It keeps a copy in memory and serves REST and WebSocket from it.
- A skipped entry, a new epoch or an error of Redis leads to a new snapshot. Every connected client then gets a full replacement.
- A client that reads too slowly is disconnected and starts again with a snapshot.
- Without a snapshot the replica is not ready.

## Consequences

- Good: replicas hold no state of their own and can be added or removed.
- Good: there is one way to repair every kind of loss.
- Bad: each replica keeps all views in memory and reads the whole log.

## Evidence

- [Lifecycle decision, "API synchronization"](../decisions/lifecycle.md), finding 8 in issue #22.
- [internal/projection/mirror.go](../../internal/projection/mirror.go), scenario 8 of `make qa-coverage`, PR #62.
