# 0007. Estimate pre-funded taker trades and never guess a cost

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

The profit of a trade between two venues depends on the size, the depth of both books, the fees and the way the assets reach the venues.

## Options considered

- **Pre-funded:** quote currency already lies on the buying venue and the asset on the selling venue. Chosen as the main model.
- **With a transfer:** buy, move the asset, sell. Kept as an indicative calculation only: the price at arrival is unknown.
- **Maker orders:** calculated with the same rules, but marked hypothetical, because a fill is not guaranteed.

## Decision

- Signals are pre-funded and take liquidity on both sides. Transfer and maker results are excluded from rankings and alerts.
- The budget is one of the configured sizes. The calculation walks through the visible levels. If the depth is not enough, the quantity is reduced and the signal says `fill: partial`.
- Net profit is the sale minus the purchase, both fees, an execution buffer and a rebalancing cost. The return is measured against the purchase cost including its fee.
- An unknown fee or conversion rate excludes the result. It never counts as zero.

## Consequences

- Good: a reader can recalculate every number from the levels in the signal.
- Bad: the result is not a profit after all possible costs. Costs without an estimate are named in `assumptions`.
- Bad: the engine creates only pre-funded taker signals. The other two exist in the pricing package and its fixtures.

## Evidence

- [Pricing decision, "Model notes"](../decisions/pricing.md), [contract, "Money and reproducibility"](../contracts/v1/README.md), PR #60.
- `Engine.request` in [internal/engine/engine.go](../../internal/engine/engine.go), [internal/pricing](../../internal/pricing).
