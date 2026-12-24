# 0021. Calculate money in exact decimals

- Status: Accepted, implemented
- Date: 2026-12-08

## Context

Exchanges send prices as decimal text. Binary floating point cannot hold most of these numbers exactly, and small errors decide whether a small profit is positive.

## Options considered

- `math/big.Float`: rejected, because it is binary and loses the decimal value.
- `shopspring/decimal`: not chosen. The record says that it panics instead of returning errors and does not guarantee exactness.
- `mattn/go-decimal` wrappers: not chosen, the record calls them abandoned.
- `github.com/cockroachdb/apd/v3`: chosen. It has no dependencies of its own and returns errors for a loss of precision.

## Decision

- Additions, subtractions and multiplications run with 60 digits and fail if a result is not exact.
- The affordable quantity is an exact fraction (`math/big.Rat`). It is rounded down to a step that both markets allow.
- Only three values are rounded, each by a documented rule: fees in a third asset (up, 8 places), the shown rate of a fee in the base asset, and the return in percent (both half-even, 8 places).
- Amounts are strings on the wire. The browser compares them as decimals too.

## Consequences

- Good: a stored signal can be recalculated to the last digit. An independent calculation with fractions checks this.
- Bad: pricing is the largest user of CPU. One book state costs about 13 ms in the load test, and 5 updates per second would need pricing to be 5 to 10 times cheaper ([capacity](../operations/capacity.md)).

## Evidence

- [Pricing decision](../decisions/pricing.md), [internal/pricing/money.go](../../internal/pricing/money.go), [frontend/src/decimal.ts](../../frontend/src/decimal.ts), `make qa-pricing`, PR #60.
