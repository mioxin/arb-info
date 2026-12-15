# Bitget order-book adapter (stage 8, #32)

## Admission first

No Bitget endpoint is dialed. `docs/market-admission.md` admits the
synthetic demo only; every Bitget cell is **U** (clauses 3.1 and 3.2 of the
API terms leave the rights for these outputs unresolved). The adapter
replays recorded, wire-shaped lines (hand-authored fixtures and the
synthetic generator).

## Channel and rules

Source: the Bitget UTA WebSocket public "Order Book Channel", topic `books`
(`catalog.yaml` → `bitget.book`). The legacy page did not answer during
the stage; the rules were taken from the current official page
(`bitgetapp.com/docs/uta/websocket/public/Order-Book-Channel`) through the
Context7 index.

- **Push shape.** `{"arg":{"instType":"spot","topic":"books","symbol":"BTCUSDT"},"action":"snapshot"|"update","data":[{"a","b","pseq","seq","maxDepth","ts"}],"ts":…}`. Entries are `[price, size]`; `data[].ts` is the venue time. The recorder adds `receivedAtMs` (and `epoch` after a reconnect); control lines are shared.
- **Sequence numbers exceed 2^53** (the documented example is `1304314508780744705`) and arrive as JSON numbers or strings. They are parsed from the token into `uint64`, never through a float, and a non-canonical token is rejected.
- **Snapshot** replaces both sides, and the book is ready on it alone; only the sequence link waits for the bridge. A snapshot older by `ts`, or of the same `ts` and not newer by `seq`, is ignored.
- **Bridge.** Until the first update links, an update with `seq <= snapshot.seq` is already contained in the snapshot and is dropped. The first update with `pseq <= snapshot.seq <= seq` is applied. An update with `pseq > snapshot.seq` is a gap. An update with `pseq == 0` before the bridge is a reset and invalidates too: otherwise its small `seq` values would pass as already contained, and a later update could re-bridge onto the new sequence space (case `reset-before-bridge`).
- **Link.** After the bridge, `pseq` must equal the previous update's `seq`.
  - `pseq == 0`, or a linked `seq` that does not advance, is a sequence reset (`reason: sequence_reset`). The catalog requires invalidation, not continuation.
  - Any other mismatch is a gap (`reason: gap`).
  - The last applied message seen again is ignored.
  - An invalid book drops updates until a fresh snapshot.
- **Checksum.** The UTA `books` channel carries no checksum.
- Sizes are absolute; `"0"` deletes. Freshness uses `data[].ts`; `source_sequence` is `{"seq": …}`.

## Code and evidence

- `internal/marketdata/bitget` sits on the shared `internal/marketdata/l2` core.
- Archive format `bitget-books-v1`, checkpoint property-tested like the other venues.
- `make qa-book` replays `testdata/book-replay/bitget/{clean-bridge,gap-recovery,sequence-reset,reset-before-bridge,reconnect}`. Expected states are hand-authored.
