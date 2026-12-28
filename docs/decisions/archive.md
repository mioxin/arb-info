# Market history and verifiable L2 archive (stage 7)

Status: accepted for epic #26 (tasks #27, #28, #29) after a design review; the review outcome is at the end.

## Scope

Spec §4.3 keeps three kinds of market history:

- L2 checkpoints plus deltas as compressed segments in S3-compatible object storage, kept for 24 hours, with a mandatory restore check (this stage);
- per-second numeric series of prices, spreads and summary volumes in VictoriaMetrics, kept for 30 days (this stage);
- detailed signals in PostgreSQL for 7 days (30 until stage 11; stage 6 already does this and prunes every 10 minutes).

No venue feed is admitted yet: `docs/decisions/collector.md` leaves the live Binance dial pending permissions. Stage 7 therefore builds the archive, the metric aggregation and replay around a **feed interface**, and drives them with a deterministic **synthetic feed** inside `market-data`. That feed is also the first real book input of `arbitrage-engine` through `market-data` (`book.state.v1.<partition>` on NATS Core, as stage 6 expects). It is off unless `MARKET_FEEDS` is set, so the stage 6 harness keeps its own feeder. Live adapters plug into the same interface when a venue use is granted; plan items 8 and 11 rerun `make qa-replay` for each.

Out of scope: live venue adapters and a Bybit-format checkpoint (stage 8), the services' own Prometheus `/metrics` endpoints (added in stage 11, see [Metrics](../reference/metrics.md)), Grafana dashboards (also stage 11, see [ADR 0011](../adr/0011-victoriametrics-for-market-series.md)).

```text
market-data process, one market loop goroutine per feed
┌──────────────────────────────────────────────────────────────────────────────────────┐
│ feed ─raw line─▶ chan(1024) ─▶ market loop: decode ─▶ book.Book ─▶ State ─▶ NATS book.state.v1.<p>
│                                  │  append raw line to the open segment (bytes, no I/O)
│                                  │  rotate on timer/size: checkpoint ─▶ closed segment
│                                  │  second boundary: sample ─▶ aggregator chan (non-blocking)
│                                  ▼
│                  per-market uploader: zstd, SHA-256, PUT object, PUT manifest ─▶ S3
│                  aggregator: 1 s batch ─▶ VictoriaMetrics /api/v1/import/prometheus
│                  pruner: every 5 min, whole segments older than 24 h
└──────────────────────────────────────────────────────────────────────────────────────┘
cmd/l2-replay: S3 ─▶ locate segment ─▶ verify SHA-256 ─▶ book.Restore(checkpoint) ─▶ apply prefix ─▶ state at T
```

## Libraries

| Need | Choice | Reason |
| --- | --- | --- |
| Object storage | `github.com/aws/aws-sdk-go-v2/service/s3` (already a direct dependency for readiness) | Official SDK; PutObject, GetObject, ListObjectsV2, DeleteObjects against SeaweedFS in Compose and any S3 in production. Path-style addressing; its own client config, separate from probes. |
| Compression | `github.com/klauspost/compress/zstd` (already in the module graph through nats.go, v1.20.5) | The de facto pure-Go zstd (BSD-3/Apache-2.0, actively released, used by NATS and Prometheus tooling). Better ratio and speed than stdlib gzip on repetitive JSON; standard frames, so a damaged segment can be inspected with the `zstd` CLI. One shared encoder (`EncodeAll`) and a memory-capped decoder. |
| Hash | stdlib `crypto/sha256` | Spec requires SHA-256. |
| VictoriaMetrics write | stdlib `net/http` POST to `/api/v1/import/prometheus` | Documented endpoint for Prometheus exposition lines with millisecond timestamps; no client library is needed. The harness reads raw samples back with `/api/v1/export`. |
| Book reduction | existing `internal/book` plus new `Checkpoint`/`Restore` | Replay runs the same reducer that produced the live book, so it proves the archived input. Verification compares against an independent control model (below). |

## Feed and market loop (#27)

```go
type Feed interface {
    Run(ctx context.Context, out chan<- []byte) error // exact recorded envelope lines, in order
}
```

A feed sends only raw lines; `market-data` decodes each with the market's reducer (`archive.Reducer.Decode`), so the archived bytes are exactly the reducer's input. The market configuration (exchange, instrument, assets, `book.Config`, partition) comes from the feed configuration file, not from the feed.

The market loop is the only goroutine that touches the market's reducer and its open segment. Per line it:

1. decodes and applies it. A line the reducer rejects (decode or validation error) leaves the book unchanged, is logged and counted, and is still archived; replay applies the same skip rule;
2. appends the line to the open segment buffer (a byte append; no compression or I/O on the live path);
3. publishes `book.State` on `book.state.v1.<partition>` when `book_version` changes (NATS Core, buffered by the client). A state left unchanged for `BOOK_REANNOUNCE` (1 s; `0` disables it) is republished byte for byte, original timestamps and `book_version` included, as the v1 contract requires of producers on a quiet market (stage 8). The engine (`engine.Apply`) ignores a state whose venue, epoch and `book_version` equal the book it already holds, so a re-announce makes no new signal revision and resets with the engine; re-announces are counted as `reannounced_states` on `GET /v1/archive/status`;
4. emits a metric sample for every second boundary the line's `receivedAtMs` crosses (below).

A ticker drives timer rotation and samples for silent seconds. Compression, hashing and upload happen in the market's uploader goroutine.

## Segments (#27)

- **Full checkpoint.** `book.(*Book).Save()` serializes the complete reducer state: config (including the current epoch), sides, `lastUpdateID`, `lastSeqKey`, `bookVersion`, `lastEventMS`, `lastReceivedMS`, `snapshotted`, `ready`, `invalidCause`, retired epochs and the buffered deltas (bounded by `BufferLimit`, non-empty only while syncing). `book.Restore(saved)` rebuilds an equal `Book`. A property test proves `Restore(Save(b))` followed by the remaining records yields a byte-identical `State()` and the same `Readiness` after every record, with cuts while syncing, after interrupts and across epoch switches. Every segment starts with a checkpoint, including the first segment of a run (the empty syncing book), so every segment is self-contained and "replay from empty state" is the first segment of a run.
- **Content.** zstd-compressed NDJSON: line 1 is `{"format":"<format>","checkpoint":{...}}`; the following lines are the raw records of the segment in arrival order, unchanged. The header format must equal the manifest's, or the segment is corrupt.
- **Reducer seam and format registry (stage 8).** The market loop and replay see a venue only through `archive.Reducer` (`Decode`, `Apply`, `State`, `Readiness`, `Version`, `Epoch`, `Save`). `Decode` parses a line without touching state, so the loop still samples and rotates on the book before the record. `Save` returns the format name, the venue's saved state and the manifest summary. Replay restores a segment through an `archive.Formats` registry (`formats.Registry()` in `internal/marketdata/formats`): `binance-depth-v1` (`internal/book`, segment bytes unchanged, pinned by a golden test), `bybit-orderbook-v1` (`internal/marketdata/bybit`, native orderbook.50 frames), `okx-books-v1` (`internal/marketdata/okx`) and `bitget-books-v1` (`internal/marketdata/bitget`); see [bybit](bybit.md), [okx](okx.md), [bitget](bitget.md). The three native venues share the `internal/marketdata/l2` core (recorder control lines, sides, clocks, epochs, the `Reducer` adapter) and keep their wire struct and sequence rules; Bybit also keeps its own epoch dispatch and recovery cutoff. The native checkpoints (Bybit, OKX, Bitget) are property-tested in `internal/marketdata/bookcase`: restored after any line of any of their qa-book cases, the reducer ends every later line in the same saved state. `binance-depth-v1` has its own property test in `internal/book`. A segment of a format the registry lacks is `unsupported_format`. Feeds-file markets carry `format` (default `binance-depth-v1`) and, for native formats, the wire `symbol`; the format picks both the synthetic encoder (`internal/marketdata/synthetic/encode.go`, one schedule, one true book, four wire shapes) and the reducer. The demo and qa-replay feeds run one market per format, so every acceptance scenario covers every format. A Bybit loss is not visible in its sequence, so the synthetic Bybit feed reports it as a recorder `interrupt`. OKX and Bitget states are published and archived, but the demo engine topology still lists only Binance and Bybit: the engine skips other venues until their use is admitted (`docs/market-admission.md`).
- **Format versioning.** `book.Restore` requires the archived `book.Config` to already carry every default the running build applies. A change that adds a `book.Config` field with a non-zero default, or changes the checkpoint shape, introduces a new format name (for example `binance-depth-v2`) and keeps reading the old one for the 24 h retention window.
- **Run and index.** Each process start draws a random 64-bit `run_id`. Segments of a market in a run get `index` 0, 1, 2, … Coverage is contiguous: segment i covers `[open_ms, close_ms)` on the market loop's clock and `open_ms(i+1) = close_ms(i)`. Rotation happens on the timer (60 s default, `ARCHIVE_SEGMENT_SECONDS`) even with zero records, or earlier, before a record that would take the buffer over 12 MiB of raw bytes. The hard cap of a segment is 16 MiB; the difference leaves room for records that share the last millisecond, which must stay in one segment. A record whose `receivedAtMs` is at or past `close_ms` (the feed clock ran ahead of the loop clock) closes the segment first, so every record lies inside its segment's coverage.
- **Keys.** `l2/<exchange>/<instrument>/<open_ms 13 digits>-<run_id 16 hex>-<index 6 digits>.ndjson.zst` and the manifest at the same key with `.json`. The instrument token is sanitized (`/` → `-`, only `[A-Za-z0-9._-]`). Keys never collide across restarts or replicas.
- **Manifest** (JSON): `format`, `exchange`, `instrument`, `run_id`, `index`, `open_ms`, `close_ms`, `records`, `ranges` (one entry per epoch seen: `epoch`, `first_seq`, `last_seq` of the native sequence of its deltas and snapshots), `checkpoint` (`epoch`, `book_version`, `quality`), `sha256` and `bytes` of the compressed object, `gap` and `incomplete`.
  - `gap: true` when the archive is known to be incomplete before this segment: the first segment of a run (the previous run may have crashed), a previous index of this run that was not written, or any carried `incomplete` interval.
  - `incomplete`: the intervals `[from_ms, to_ms)` of this market that failed to archive since the last written manifest, merged when adjacent and capped at 32 entries (`incomplete_truncated: true` past that; the index chain stays the authority).
- **Write path and bounds.** Records over 1 MiB are rejected before the reducer (neither applied nor archived). A segment never closes inside a millisecond that already has records, so every record lies inside its segment's coverage. A closed segment goes to the market's upload queue, bounded at 4 segments. Upload order: object, then manifest; a segment without a manifest does not exist for replay. Each upload retries with backoff within a budget of three quarters of the segment duration, 45 s by default. A restart of SeaweedFS takes about 20 s, so it costs nothing. The budget stays below the segment duration: otherwise the queue would fill during an outage, and segments would be dropped without an attempt. Segments that close early because of their size come faster than that, so then the queue can fill. A failed upload, or a segment dropped because the queue is full, is an incomplete interval: logged, counted, shown on `GET /v1/archive/status`, carried by the next written manifest, and its index is never reused, so replay sees the hole. The live path never waits for S3. Worst-case memory per market is 6 × 16 MiB = 96 MiB of raw bytes (one segment open, four queued, one in upload) plus the compressed copy in flight. The synthetic feeds stay far below that. **Condition for real feeds (#96):** `deploy/helm/arb` limits a `market-data` pod to 128 MiB, and a pod can collect several markets. Before a real feed is switched on, measure its segments and set the limit, or the queue, so that an outage of the store cannot end the process. The writer refuses a segment the reader would reject (a checkpoint line that does not fit the reader's 16 MiB line buffer, decoded content or object over 32 MiB): it counts as a failed upload and an incomplete interval, never as written.
- **Shutdown and crash.** On SIGTERM the loop closes the open segment and the uploader drains for at most 5 s (inside Compose's 7 s grace); at the deadline the in-flight upload is cancelled and everything left is logged as incomplete. A crash loses the open segment and the queue; the next run's first segment has `gap: true`. Both are documented limits like stage 6's publish gap.
- **Readiness.** Archive and metric-store outages must not make `market-data` unready (§4.2, §4.4): S3 and VictoriaMetrics leave its `/ready`; their state shows on `/v1/archive/status` and in the archive counters.

## Retention (#28, #27)

- The pruner in `market-data` lists `l2/` every 5 minutes and deletes segments whose key time satisfies `open_ms + segment duration + 60 s slack < now − 24 h`, manifest first, then the object. Pruning by key needs no manifest reads and also removes objects whose manifest was never written. Data younger than 24 hours is never pruned; the overshoot is at most one segment duration + slack + prune interval (≈ 7 minutes with defaults).
- VictoriaMetrics keeps 30 days (`-retentionPeriod=30d`, already in Compose).
- PostgreSQL detailed signals keep 7 days ([lifecycle.md](lifecycle.md)).

## Replay (#29)

`cmd/l2-replay -exchange binance -instrument BTC/USDT -at <RFC 3339 | unix ms>` prints JSON; the logic is `archive.Replay(ctx, store, market, T, now)`:

1. List the market's manifests; a manifest that does not parse is a corrupt segment.
2. Find the segment with `open_ms <= T < close_ms` (the index chain decides the reason first). If none exists:
   - `retention` when `T < now − 24 h`;
   - `missing_segment` when T lies between two segments of the same run (an index is missing);
   - `archive_gap` otherwise (between runs, or before the market's first segment).
3. GET the object; a 404 is `missing_segment`; a size or SHA-256 mismatch, a decode failure or an unparsable checkpoint is `corrupt_segment`, and another format is `unsupported_format`. The hash is checked before decompression; the decoder caps memory.
4. `book.Restore(checkpoint)`, then apply records in order until the first record with `receivedAtMs > T`. The result is `{exact: true, state, ready, reason}` where `ready`/`reason` are `Readiness(T)`.
5. When not exact: `{exact: false, reason, resume_at_ms}`, where `resume_at_ms` is the `open_ms` of the next segment after T whose object verifies: exact replay resumes at that checkpoint.

A written segment covering T is still not exact when a manifest opened within 10 minutes of T reports T inside an `incomplete` interval (a late record archived in a later segment). A late-record interval carried later than that, for example after a long S3 outage, is not seen; replay is then exact but lacks the late record. Late records need a stalled loop for more than a second and are counted on `/v1/archive/status`.

`-segment <key>` replays a whole explicit segment, which the harness uses to prove adjacent checkpoints agree.

## Metrics (#28)

- **Sampling on the live path, aggregation off it.** For second `s` (sample time `t = s·1000`), the sample is the book after every record with `receivedAtMs <= t`, with readiness `Readiness(t)`. The market loop takes it when a line with `receivedAtMs > t` arrives (before applying it) or when the ticker passes `t + 250 ms` in silence. It extracts top-of-book and depth and sends a small struct to the aggregator with a non-blocking send (overflow counted). Each sample therefore equals `replay(at = t)`.
- **Series** (labels only `exchange`, `instrument`; the series count is markets × 6; side is folded into the name to stay inside the spec's label list):
  - `arb_l2_ready` 0/1 every second;
  - only when ready at `t`: `arb_l2_best_bid`, `arb_l2_best_ask`, `arb_l2_spread_bps`, `arb_l2_depth_bid_quote`, `arb_l2_depth_ask_quote` (quote notional of the top 10 levels per side; numeric for charts only, money stays decimal elsewhere). Stale prices are never drawn as live.
- **Archive counters** were part of the same import until the services got `/metrics` in stage 11. They are served only there now ([Metrics](../reference/metrics.md#market-data)), so that no number exists twice. The `arb_l2_*` series stay a push: a sample has the time of its record and there is one for every second, which a collector that visits at its own times cannot give, and `make qa-replay` compares them with the replayed book.
- **Flush.** One aggregator posts the batch every second with millisecond timestamps. A failed post drops that batch (counted, logged); nothing accumulates.

## Synthetic feed

`internal/marketdata/synthetic` generates `binance-depth-v1` records from a seeded random walk at a configured rate. `receivedAtMs` is wall time made strictly increasing per market (`max(now, last+1)`), so a millisecond identifies one record and freshness rules apply unchanged.

Schedule (deterministic from the seed and configuration):
- a snapshot, then deltas that move, add and delete levels (quantity 0);
- occasional duplicate and overlapping deltas (the reducer drops them; the true book is unchanged);
- periodic reconnects (interrupt, new epoch, deltas buffered for longer than one segment, then a snapshot), so a syncing book with buffered deltas always crosses a rotation;
- periodic injected sequence gaps (one range skipped, then a fresh snapshot), exercising the gap and stale-snapshot paths.

The first epoch is random per process start so `(book_epoch, book_version)` evidence stays unique. Reconnect epochs are `<first>-r<n>`, derived from the fixed first id, so the id length stays bounded however long the feed runs. The book still keeps every retired epoch and each checkpoint carries them, so the checkpoint grows by one short id per reconnect (about 55 KiB a day at the demo cadence) and resets on restart; the write-side guard turns an eventual overflow into an incomplete interval. Pruning retired epochs in `internal/book` is a stage 8 follow-up. The generator keeps its own true book (a price → quantity map, independent of `internal/book`). When `SYNTHETIC_CONTROL_DIR` is set (synthetic mode only), it appends to `<dir>/<exchange>.ndjson` a control line between records: `receivedAtMs` of the last record, `expect` (`ready` once a delta has bridged after the last snapshot and no disruption is pending, otherwise `invalid`), and the full true book when ready. Configuration is `deploy/feeds/demo.json` with the two demo markets matching `deploy/topology/demo.json`.

## Configuration

`market-data` reads: `MARKET_FEEDS` (feeds file; unset keeps the pre-stage-7 health-only service), `NATS_URL`, `ARCHIVE_S3_ENDPOINT`, `ARCHIVE_S3_BUCKET`, `AWS_REGION` and the standard AWS credential variables, `METRICS_URL` (VictoriaMetrics base URL; unset disables the push), `ARCHIVE_SEGMENT_SECONDS` (60), `BOOK_REANNOUNCE` (Go duration, `1s`; `0` disables re-announce, otherwise at least the 250 ms sample tick) and `SYNTHETIC_CONTROL_DIR` (acceptance only). The archive variables are distinct from the generic `S3_*` readiness probe so the archive never gates `/ready`. `cmd/l2-replay` reads the same archive variables.

## Verification: `make qa-replay`

`qa/replay/run.sh` starts a disposable NATS, SeaweedFS and VictoriaMetrics (tmpfs, unique project, full teardown), runs the real `market-data` (synthetic feeds, 5 s segments, control file) and `arbitrage-engine` binaries, and `cmd/replay-verify` checks, recording revision, inputs, expected and observed results under `.omo/evidence/qa-replay/`:

1. **intermediate books**: replay at ≥ 20 control points per market reproduces the control book exactly (all levels, decimal strings), with `exact: true`, `ready: true`;
2. **level deletion**: control points right after a level deletion show it gone;
3. **empty state**: replay inside the first segment of the run starts from the empty syncing book;
4. **segment boundaries**: for every adjacent pair, replaying all of segment k equals segment k+1's checkpoint, at least one of them taken while syncing with buffered deltas;
5. **disruptions**: during a reconnect or injected gap, replay reports `ready: false` where the control says `invalid`;
6. **missing segment**: deleting a segment (both objects; object only; manifest only) makes replay inside it non-exact with `missing_segment`, `resume_at_ms` equal to the next segment's start, and replay there exact;
7. **corrupt segment**: flipped bytes and an unparsable manifest give `corrupt_segment` with the same resume rule;
8. **retention boundary**: the pruner run with an injected `now` deletes exactly the segments past the cutoff; replay before it reports `retention`, after it stays exact;
9. **archive failure while the engine works**, and **shutdown with the archive down** (SIGTERM while S3 is stopped: exit 0 within 7 s): with S3 stopped, `market-data` `/ready` stays 200, book states keep arriving on NATS, the engine stays ready, and `/v1/archive/status` reports the failure; after S3 returns, the next manifest carries `gap: true` and the interval, replay inside it is non-exact and exact again afterwards;
10. **metrics**: through `/api/v1/export`, `arb_l2_ready` has one point per second per market; price series exist only in ready seconds; `arb_l2_best_bid` at sampled seconds equals `replay(at = t)`'s best bid; the `arb_l2_*` series count equals markets × 6.

Unit and race tests cover the checkpoint property, segment encoding, manifest chain rules, replay reasons on an in-memory store, retention arithmetic, sampling and the aggregator.

## Review outcome

Every finding on the first draft is resolved above:

| Finding | Resolution |
| --- | --- |
| Checkpoint lacked reducer state; `null` checkpoints blocked replay from empty state | Full `Checkpoint`/`Restore` in `internal/book`, every segment self-contained, property test |
| A deleted segment was invisible; keys could collide; a crash lost intervals silently | `run_id` + contiguous `index`, coverage `[open_ms, close_ms)`, timer rotation, run-boundary `gap` |
| Record drops inside a segment were undefined | The market loop appends synchronously; only closed segments are queued; drops are whole segments |
| Raw input could diverge from the reducer input | Feeds send raw lines only; one decode path; one skip rule for rejected records |
| Format tied to Binance; one sequence range across epochs | `format` field, per-epoch `ranges` |
| Time cut and control alignment ambiguous | Strictly increasing `receivedAtMs`, prefix rule, control lines between records |
| Metric semantics, empty and invalid seconds, flaky comparison | Samples on record time, `arb_l2_ready`, prices only when ready, compared with replay through `/api/v1/export` |
| S3 outage made `market-data` unready | S3 and VictoriaMetrics leave `/ready`; smoke expectations updated |
| Pruning order and orphans | Prune by key time, manifest first |
| Unbounded memory | Byte-bounded segments, per-market queue of 4 |
| Code review: unbounded shutdown drain with S3 down; out-of-order loss intervals merged wrongly; replay reason depended on distance; first record could count as late; undecodable lines moved the clock; feed outlived the loop; control-file name collision | In-flight upload cancelled at the drain deadline (tested with storage down, and in `qa-replay` 9c); sorted interval merge and subtraction; index chain decides before the late-record lookup; writer starts before the feed; one clock rule; the loop waits for the feed; control files named by exchange and instrument |
| `prev_sha256` hash chain suggested | Not adopted: the index chain detects deletion and per-object SHA-256 detects corruption; a hash chain defends against deliberate substitution, outside the threat model of a private bucket |
| Second code review: reconnect epoch ids grew with every reconnect, so after about a day the checkpoint passed the reader's line limit and segments stopped replaying while status said written; `qa/replay/run.sh` lost the evidence path on failure | Epoch ids derive from the fixed first id (test: 1,000 reconnects stay bounded); write-side size guard matching the reader (test); `run.sh` keeps the exit status without tripping `set -e` |
| Depth "summary volumes" | Top-10-level notional per side; depth at the standard sizes can be added later as metric names without new labels |
