# 0060. Keep only the latest book of each market at the engine input

- Status: Accepted, implemented
- Date: 2026-12-24

## Context

At the time of the decision, books waited in front of the calculation in a queue in order of arrival. It held 1,024 states and dropped the new one when it was full. Under overload the engine then calculated old books: at 4 updates per second every signal had expired before it reached a client, and no current signal was shown.

## Options considered

- Keep the queue. Rejected: the measurement confirmed the collapse.
- Keep only the latest state of each market. Not enough: a book that was ready, invalid and ready again would look as if it had been ready all the time, and its signal would live on across the interruption.
- Keep the latest state and the first invalid one before it. Chosen.

## Decision

- Each market has a slot with its latest waiting state. A newer state replaces it.
- The first invalid state that waits is never replaced. The engines get it before the latest one, so it ends the signals of that book. At most two states wait per market.
- Waiting markets are served in turn, one state each.
- The engine counts states that were replaced (`merged_books`) and ready states that were already too old when an engine got them (`late_books`).

## Consequences

- Good: under overload signals are updated less often, but they stay current. At 4 updates per second the share of current signals in REST answers rose from 0 % to 100 %. 15.8 % of the states were replaced, and none was too old.
- Good: the number of markets limits the memory of the input.
- Bad: some states are never calculated. A short opportunity can be missed, and so can a short time without profit; the episode then looks continuous.
- Bad: replacing a state can end a signal although the opportunity goes on. The legs are then too far apart for a moment ([0005](0005-freshness-limits.md)), the signal is withdrawn as `stale_book` and returns as a new episode. The fix, to take all waiting states of an asset at once, belongs to the postponed work on pricing ([0059](0059-accept-two-updates-per-second.md)).
- Bad: history and the notifier still fall behind in an overload. The burst was not measured again.

## Evidence

- [Capacity, "Overload with slots" and "Work chosen for #87"](../operations/capacity.md), [lifecycle decision, "Engine host and publication"](../decisions/lifecycle.md), issue #87, PR #97.
- [internal/enginehost](../../internal/enginehost), file `input.go`. Current values: [limits](../reference/limits.md#calculation).
