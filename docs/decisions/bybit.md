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

## Archive format (stage 8)

Recorded lines are archived as `bybit-orderbook-v1`: the native frame plus
the recorder's `receivedAtMs`, and the `interrupt`/`epoch` control lines.
`bybit.Save`/`bybit.Restore` carry the complete reducer state, including the
snapshot history the duplicate-snapshot rule compares against; a property
test proves a restored book makes the same decision as the original for
every later event. The history is bounded: `lastSeq` never decreases inside
an epoch and a snapshot below it is ignored before the history comparison,
so frames below `lastSeq` are dropped when it advances without changing any
decision. The archive writer still refuses an oversize segment rather than
storing one the reader would reject.
