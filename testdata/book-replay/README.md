# Synthetic depth-stream replay cases

Each directory under this root is one `make qa-book` acceptance case. `events.ndjson` is a recorded-shape stream: depth payloads keep the venue's documented wire fields (`U`, `u`, `E`, `b`, `a`, `lastUpdateId`) with Binance-style eight-decimal price and size strings, and every event carries the recorder's `receivedAtMs` clock. The `interrupt` kind models a dropped connection or ingest queue overflow.

`case.json` fixes the stream identity and limits, then verifies ordered checkpoints: after N events, evaluate readiness at an explicit `nowMs` (no hidden wall clock) and compare the emitted `book.state.v1` against the expected state. Expected levels, versions, sequences and times in every `case.json` were calculated by hand from the recovery rules in `catalog.yaml`, independently of the engine implementation. A case fails on the first mismatch and `qa/book/run.sh` exits nonzero.

The cases cover the stage 3 acceptance set: clean replay with a bridging snapshot and duplicate discard (`clean`), a sequence gap that invalidates the book and blocks calculations until a fresh snapshot recovers (`gap-recovery`), a reconnect cycle (`reconnect`), ingest queue overflow while syncing (`overflow`, buffer limit 3), and freshness expiry during silence (`stale-silence`).
