# market-data

Rebuilds the order book of every configured market from its update feed, publishes the book for the engines, keeps the raw updates in an archive and pushes a few numbers per second to the metric store.

| | |
| --- | --- |
| Inputs | Feeds file (`MARKET_FEEDS`). Today every feed is a synthetic generator inside the process |
| Outputs | `book.state.v1.<partition>` on NATS Core, archive segments in S3, series in VictoriaMetrics |
| State | In memory only: one book per market. The archive is output, it is not read at start |
| HTTP | `/health`, `/ready`, `GET /metrics`, `GET /v1/archive/status` |
| Settings | [Configuration](../reference/configuration.md#market-data) |

It uses neither PostgreSQL nor Redis. Without `MARKET_FEEDS` it collects nothing and only answers health checks.

## How it works

One goroutine per market owns that market's book, so no book needs a lock.

```mermaid
flowchart LR
    feed["Feed"]
    loop["Market loop"]
    reducer["Reducer<br/>venue rules"]
    nats["NATS Core"]
    writer["Archive writer"]
    s3["S3"]
    agg["Metric aggregator"]
    vm["VictoriaMetrics"]

    feed -->|"raw lines"| loop
    loop -->|"one record"| reducer
    reducer -->|"new book version"| loop
    loop -->|"complete book"| nats
    loop -->|"raw lines"| writer
    writer -->|"segment and manifest"| s3
    loop -->|"one sample per second"| agg
    agg -->|"push every second"| vm
```

1. The loop reads a raw line and gives it to the *reducer*, the code that knows how one venue numbers its updates.
2. When the book version changes, the loop publishes the complete book. A receiver never needs an earlier message.
3. When nothing changes for a second, the loop publishes the last book again (`BOOK_REANNOUNCE`). An engine that has just started therefore gets every book soon. The book keeps its original times, so a repeat does not make old data look fresh.
4. The raw line also goes to the archive writer.

Four formats exist: `binance-depth-v1`, `bybit-orderbook-v1`, `okx-books-v1` and `bitget-books-v1`. The last three share `internal/marketdata/l2`. The states of a book are in [state machines](state-machines.md#order-book).

A published book is either `ready` or `invalid`. An invalid book has empty sides and a reason. The published book says nothing about its age: the engine judges that with its own clock. Only the series `arb_l2_ready` takes age into account here; it is 0 for a book older than `max_age_ms`.

## Archive

The writer collects the raw lines of a market into *segments* of one minute (`ARCHIVE_SEGMENT_SECONDS`). A segment begins with a *checkpoint*, the complete state of the book at its start, so each segment can be replayed alone. A manifest with the checksum is written after the segment. A segment without a manifest does not count.

Segments are kept for 24 hours. `cmd/l2-replay` rebuilds a book at a moment in the past, or says why it cannot. See [archive and replay](flows.md#archive-and-replay), [the object layout](data.md#object-storage) and [the decision](../decisions/archive.md).

## Failure behaviour

| Failure | What happens |
| --- | --- |
| Gap in the update numbers | The book becomes invalid, is published as invalid and waits for a new snapshot. It is never repaired by guessing |
| NATS unreachable at start | The process tries for 10 seconds, then it ends with an error |
| NATS refuses a book | The book is lost, the process stays ready. It logs the refusal and counts it, which raises [an alert](../operations/runbooks.md#nats-refuses-a-service) |
| NATS lost later | It reconnects without limit. `/ready` answers 503. The NATS client buffers the books published meanwhile, up to 8 MiB, and sends them after the reconnect; further books are lost. Old books do not become signals, because the engine calculates only while both books are within `max_age_ms` by its own clock. The current book follows within about a second |
| S3 unreachable | Collection continues. A segment gets 45 seconds of upload attempts, or three quarters of `ARCHIVE_SEGMENT_SECONDS`, which covers a restart of the store. Then it is given up, counted and recorded as an incomplete interval in a later manifest |
| VictoriaMetrics unreachable | Samples wait in a buffer of 4096. Failed pushes are dropped and counted |
| Shutdown | The archive writer has 5 seconds to finish |

An archive or metrics outage does not make the service unready, because signals do not depend on either. The counters of both, and the time of the last record of each market, are at [`/metrics`](../reference/metrics.md#market-data). Only the market series are pushed, because each value belongs to the second of its record.

## Main packages

| Package | Purpose |
| --- | --- |
| `internal/marketdata` | Start, feeds file, market loop |
| `internal/marketdata/formats` | List of known formats. A feed whose format cannot be replayed is refused at start |
| `internal/book` | Book type, Binance rules, freshness |
| `internal/marketdata/l2` with `bybit`, `okx`, `bitget` | Rules of the other venues |
| `internal/marketdata/synthetic` | Generated feeds with gaps, reconnects and duplicates |
| `internal/archive` | Segments, manifests, retention, replay |
| `internal/marketmetrics` | Series and push |

Related decisions: [ADR 0018](../adr/0018-native-exchange-adapters.md), [ADR 0019](../adr/0019-books-fail-closed.md), [ADR 0037](../adr/0037-replayable-book-archive.md), [ADR 0038](../adr/0038-synthetic-feeds.md).
