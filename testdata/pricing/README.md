# Pricing fixtures

Each directory holds one recorded `case.json`: a request (two ready books,
market rules, fee schedules, requested quote size and explicit costs) and the
complete expected `Result`.

Expectations are independent of the engine: every money field was
cross-checked against the `math/big.Rat` reference implementation in
`internal/pricing/reference_test.go` at authoring time, and
`TestFixtureExpectations` re-verifies both the byte-exact expectation and
the rational recomputation on every test run. The golden case (buy 1 at 100,
sell 1 at 102, 0.1% quote fees) yields net 1.798 USDT over the 100.10 USDT
purchase-cost denominator.

Coverage: standard sizes 100/1 000/10 000 USDT, multi-level walks, partial
depth on both sides, base-settled fees with an explicit rate, third-asset
fees with an unknown conversion, unknown fee rates, maker and transfer
scenarios (complete and incomplete), venue limit rejections, and the
zero-quantity boundary.
