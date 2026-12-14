# Bybit admission decision

## Permission matrix first

Stage 5 does not enable a live Bybit collector. The current catalog is
`mode: synthetic_only` with `approved_live_venues: []`, so no exchange
endpoint or credential is used by this slice.

| Venue | Market data permission | Trading permission | Stage 5 status |
| --- | --- | --- | --- |
| Bybit | Not confirmed | Not confirmed | Synthetic replay only; live test pending permissions |

## Recorded-fixture scope

The slice uses `testdata/slice/golden-slice/bybit.ndjson` and the
`orderbook.50` parser. The adapter enforces the documented native frame
shape, absolute delta sizes, zero-level deletion, snapshot replacement,
sequence presence, capture-time ordering, and connection-epoch ownership.

Live validation is a follow-up task after the permission matrix is confirmed.
