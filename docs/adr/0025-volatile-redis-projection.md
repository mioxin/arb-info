# 0025. Keep the current signals in a Redis that forgets

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

The API needs the list of active signals at once and every change after it. This list is a **projection**: it is derived from the signal stream and can be built again.

Clients follow changes by a cursor, a number that grows by one. If Redis restarted from an old snapshot, the cursor would jump back while everything else looked unchanged.

## Options considered

- Redis with persistence. Rejected in the design review for the reason above.
- Redis without persistence, filled again after each restart. Chosen.

## Decision

- Redis runs without snapshots and without an append-only file, and must not evict keys. The writer checks this at start and refuses any other configuration.
- One Lua script changes the state, the cursor and the change log together, so a change is announced only with its state.
- A restart empties Redis and gives the projection a new epoch. The engines then publish their active signals again.

## Consequences

- Good: Redis needs no backup, and a restart cannot show old signals as new.
- Bad: after a restart the list is empty until the engines have answered.
- Bad: a managed Redis that forbids `CONFIG GET` cannot be used.

## Evidence

- [Lifecycle decision, "Projection"](../decisions/lifecycle.md), finding 2 in issue #22.
- `Start` in [internal/projection/redis.go](../../internal/projection/redis.go), `make qa-lifecycle`, PR #62.
