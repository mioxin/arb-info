# 0046. Compare alert rules with the results of the engine

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

A user sets a threshold and expects an alert exactly when the page shows such a profit.

## Options considered

- Calculate the profit again in the notifier. Not chosen: alerts, the API and the page must use the same presets and fees.
- Compare the numbers in the signal itself. Chosen.

## Decision

- A rule watches one view, that is, one preset and one size. It compares the net profit or the return of the signal with its threshold.
- Crossing the threshold creates one alert. The rule can fire again in the same episode only after the value has fallen below a second, lower or equal limit.
- Events that are read again after a reset of the consumer do not create alerts for revisions already seen.

## Consequences

- Good: an alert always equals the signal of the API at the same revision.
- Bad: a rule can use only the presets and sizes of the topology file. A rule for a view that no longer exists is shown as invalid.

## Evidence

- [Contract, "Notifier"](../contracts/v1/README.md), issue #39.
- [internal/notify](../../internal/notify), scenario 6 of `cmd/channels-verify`, PR #77.
