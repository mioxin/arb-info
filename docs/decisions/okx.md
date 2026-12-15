# OKX order-book adapter (stage 8, #31)

## Admission first

No OKX endpoint is dialed. `docs/market-admission.md` admits the synthetic
demo only, and its OKX column has two **W** cells: raw price display to
participants and future paid signal distribution. Written authorization
under OKX API Agreement sections 9.3 and 9.4 is outstanding. The adapter
replays recorded, wire-shaped lines (hand-authored fixtures and the
synthetic generator); a live collector needs that authorization and a
`market-admission.md` change first.

## Channel and rules

Source: the OKX v5 WebSocket "Order book channel", public channel `books`
(`catalog.yaml` → `okx.book`). The page itself did not answer during the
stage, so the rules were taken from the same official page through the
Context7 index of `okx.com/docs-v5/en`.

- **Push shape.** `{"arg":{"channel":"books","instId":"BTC-USDT"},"action":"snapshot"|"update","data":[{"asks","bids","ts","checksum","prevSeqId","seqId"}]}`. Each entry is `[price, size, "0" (deprecated), order count]`. `ts` is a millisecond string. The recorder adds `receivedAtMs` (and `epoch` after a reconnect); `interrupt` and `epoch` control lines are shared with the other venues.
- **Snapshot** (`prevSeqId` is always -1) replaces both sides. A snapshot older by `ts`, or of the same `ts` and not newer by `seqId`, is a repeat or a straggler and is ignored, so it cannot roll the book back or show older levels under a newer freshness time. A snapshot after a sequence reset has a lower `seqId` but a newer `ts` and is applied.
- **Update.** `prevSeqId` must equal the previous message's `seqId`. Sizes are absolute; `"0"` deletes the level.
  - A linked update with `seqId < prevSeqId` is the documented sequence reset after maintenance and is applied.
  - A linked update with `prevSeqId == seqId` and no levels is the documented keep-alive: the book does not change and freshness is not renewed. A `prevSeqId == seqId` update that carries levels is undocumented and invalidates the book (`invalid_book`): it cannot be ordered against the next update.
  - The last applied message seen again is ignored.
  - Any other link is a gap: the book becomes invalid (`reason: gap`) and updates are dropped until a fresh snapshot.
- **Checksum.** The channel documents `checksum` as deprecated and fixed to 0, so there is nothing to verify and the field is not read.
- **Sequence range.** `seqId` is kept as an `int64`, not limited to the JSON-safe 2^53: it travels on as a string (`source_sequence`) and an unsigned manifest counter.
- **Freshness** uses `ts` (venue time) with the shared inclusive `max_age_ms` boundary; `source_sequence` is `{"seqId": …}`.

## Code and evidence

- `internal/marketdata/l2` is the core shared with Bitget (absolute-size sides, clocks, epochs, `book.state.v1`); `internal/marketdata/okx` holds the wire decoder and the link rule.
- Archive format `okx-books-v1`: the original push line plus `receivedAtMs`. Its checkpoint is property-tested: a reducer restored at any point of any case continues identically.
- `make qa-book` replays `testdata/book-replay/okx/{clean,gap-recovery,linked-reset,reconnect}`. Expected states are written by hand from the rules above, independently of the code.
