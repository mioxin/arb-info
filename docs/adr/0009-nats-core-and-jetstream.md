# 0009. Send books over NATS Core and signals over JetStream

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

Two kinds of messages flow between the services. A book state is complete and is replaced by the next one. A signal change must reach history even if a consumer is down for a while.

NATS Core delivers only to subscribers that are connected now. JetStream is the part of NATS that stores messages.

## Options considered

- One transport for both. Not chosen: storing every book state protects nothing, because the next one replaces it.
- NATS Core for books, JetStream for the signal lifecycle. Chosen.

The reason for NATS over another broker was not recorded.

## Decision

- Books: `book.state.v1.<partition>` on NATS Core, always complete. `market-data` repeats an unchanged state every second (`BOOK_REANNOUNCE`), so a subscriber that missed one recovers.
- Signals: stream `SIGNALS` with `signal.upsert.v1.*`, `signal.withdraw.v1.*` and `signal.epoch.v1.*`. It keeps messages for at most 1 hour or 1 GiB and drops the oldest first.
- Refresh requests: `engine.refresh.v1` on NATS Core.

## Consequences

- Good: a restarted consumer continues where it stopped, within the limits of the stream.
- Bad: under load the size limit is reached first. The stream then holds 14 minutes at 2 updates per second, not an hour ([capacity](../operations/capacity.md)).
- At first everyone could read and write all messages. [0065](0065-nats-user-per-service.md) gives each service its own rights.

## Evidence

- [Contract, "Wire formats"](../contracts/v1/README.md), [internal/signals/stream.go](../../internal/signals/stream.go), [archive decision](../decisions/archive.md), PR #55, #62 and #66.
