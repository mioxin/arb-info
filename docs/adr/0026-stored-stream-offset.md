# 0026. Store the stream position together with the effect

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

JetStream delivers a message at least once. A consumer can stop after it has saved its result and before it has confirmed the message. The message then comes again. Messages can also be lost when the stream reaches its limits.

## Options considered

- Several messages in flight for more speed. Tried and rejected: `make qa-lifecycle` showed that a repeated message then arrives after newer ones. It looked like a gap first and like a duplicate later, and was skipped.
- One message in flight, with the position stored next to the effect. Chosen.

## Decision

- A consumer stores the sequence number of the last message in the same transaction as its effect: in PostgreSQL for history and the notifier, in the Lua script for Redis.
- A repeated number changes nothing. A skipped number is a gap: history and the notifier record it, and the engines are asked to publish their active signals again.
- Each consumer has at most one unconfirmed message (`MaxAckPending` 1). A failing message is retried in place, so later ones cannot overtake it.

## Consequences

- Good: every message takes effect once, and every loss is visible.
- Bad: one transaction and one round trip per message limit the speed. History handled 169 to 185 events per second under load, the notifier 201 to 220 ([capacity](../operations/capacity.md)).

## Evidence

- [Lifecycle decision, "History"](../decisions/lifecycle.md), [internal/signals/fenced](../../internal/signals/fenced), [internal/signals/stream.go](../../internal/signals/stream.go), PR #62 and #76.
