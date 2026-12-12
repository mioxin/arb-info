# Pricing money core: apd/v3

## Decision

The stage 4 money core (`internal/pricing`) uses `github.com/cockroachdb/apd/v3` pinned at `v3.2.3` for all decimal arithmetic, per the implementation plan (§ decisions table: money = apd/v3 in `internal/pricing`, decimal strings on the wire, independent rational references). The sizing bound runs on exact `math/big.Rat` rationals because the continuous affordable quantity is generally not a finite decimal; the executable quantity handed to the money core always is.

## Library admission

- **Pin:** `github.com/cockroachdb/apd/v3 v3.2.3` (latest tag at adoption time).
- **Provenance:** CockroachDB (github.com/cockroachdb/apd); maintained as the decimal engine of CockroachDB and used by Cosmos SDK and others.
- **License:** Apache-2.0 (permissive, compatible with this repository).
- **Dependency footprint:** zero transitive dependencies; `go.mod` gains exactly one direct require; `go.sum` gains one module. Pure Go, panic-free by design; conditions (Inexact, Overflow) are returned as errors via context traps.
- **Vulnerability posture:** `govulncheck ./...` clean at adoption (baseline recorded with this stage); no known advisories against apd v3.2.3 at the check date. Re-scan runs in the stage 2 smoke gate.
- **Alternatives:** `shopspring/decimal` (unmarshal/marshal conveniences, but panics rather than traps and no exactness guarantees), `mattn/go-decimal` wrappers (abandoned), raw `math/big.Float` (binary, loses decimal identity — rejected outright: wire values are exact decimal strings).

## Arithmetic policy

- **Exact context:** precision 60, `Traps = Inexact | Overflow`. Every addition, subtraction and multiplication in the money path is exact or returns an error; there is no silent approximation.
- **Sizing:** the affordable-quantity bound is an exact rational (`big.Rat`); the executable quantity is floored to the least common multiple of both markets' quantity steps and is always a finite decimal. The buy cost plus the buy fee never exceeds the requested quote budget.
- **Fees:** quote-settled fees are `rate x gross` exact. Base-settled fees charge `rate x filled` in base; their quote value is `rate x gross` (the volume-weighted price cancels algebraically) unless the preset pins an explicit `quote_rate`. Third-asset fees require an explicit `quote_rate`; the charged amount is the exact rational **ceiling** at 8 decimals (computed in `math/big.Rat`, because apd `Quantize` zeroes the coefficient when the shift exceeds its digits), so it never understates the due fee; the same post-rounding debit feeds sizing via an exact monotone search, the denominator and the net. An unknown rate or conversion is an exclusion, never a zero.
- **Rounded outputs:** only three values are rounded, each documented: third-asset fee amounts (ceiling, 8 dp), the emitted base-fee `quote_rate` display value (volume-weighted price, half-even, 8 dp), and `return_on_purchase_cost_pct` (half-even, 8 dp, after a 60-significant-digit half-even division whose only error is beyond the 52nd digit of any bounded input).
- **Canonical strings:** no exponent, no trailing fractional zeros, `"0"` for zero — the v1 wire form.

## Model notes

- Net profit = sell gross − buy gross − buy fee − sell fee − execution buffer − rebalancing cost (− known transfer fee on transfer routes). The return denominator is buy gross + buy fee, per the specification formula, and is always reported with the percentage.
- Depth shortage caps the executable quantity and is published (`fill: partial` + exclusion); it never hides behind the preset size.
- Maker scenarios are computed with the same rules but marked hypothetical and excluded from rankings and alerts. Transfer routes are indicative: unknown fee, latency or availability marks the route incomplete, and the sale price at transfer arrival is an explicit scenario estimate.

## Verification

`make qa-pricing` gates: the package tests (golden case, standard sizes 100/1 000/10 000 USDT, 300 seeded randomized routes cross-checked against an independent `big.Rat` reference, fee monotonicity, depth-consumed-once, budget and step invariants), the CLI replay of every recorded fixture, and a mutation probe that proves a corrupted expectation fails the gate. Recorded fixture expectations are locked twice: byte-exact against the engine and money-field-exact against the rational reference in `internal/pricing/fixture_test.go`.
