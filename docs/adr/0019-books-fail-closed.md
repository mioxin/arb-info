# 0019. Block a book after any doubt until a new snapshot

- Status: Accepted, implemented
- Date: 2026-12-07

## Context

An order book is built from a snapshot and a sequence of changes. One missing change makes all later prices doubtful.

## Options considered

- Go on after a gap and hope that later changes repair the book. Rejected: a damaged book could give a false signal.
- Make the book invalid and wait for a new snapshot. Chosen.

## Decision

- Each venue has its own rule for a complete sequence. A gap, a lost connection, a full buffer, a snapshot that is too old or a reset of the sequence makes the book invalid. OKX is an exception: its documented reset after maintenance is linked to the previous message and is applied.
- An invalid book has empty sides and a reason. No signal is calculated from it.
- Every connection has an **epoch**, an ID that is never used again. Messages of an old connection cannot change the book of the new one.
- A message whose exchange time lies after its receipt is rejected.

## Consequences

- Good: missing data removes signals and never creates them.
- Bad: every gap costs the time until the next snapshot.
- Bad: a venue clock a few milliseconds ahead would reject every message. A tolerance is needed before a live connection (#70).

## Evidence

- [Collector decision](../decisions/collector.md), [OKX](../decisions/okx.md), [Bitget](../decisions/bitget.md), [Bybit](../decisions/bybit.md).
- [internal/book](../../internal/book), [internal/marketdata/l2](../../internal/marketdata/l2/l2.go), `make qa-book`.
