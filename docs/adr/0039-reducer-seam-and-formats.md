# 0039. Put every venue behind one interface with its own archive format

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

The first book code knew only the format of one venue. Three more venues have other messages and other rules for a complete sequence. The part that turns messages into a book is called a **reducer**.

## Options considered

- Adapters that stand alone and are tested alone. Rejected: no venue rule would then run through the whole system.
- One reducer interface used by the live path and the replay. Chosen.

## Decision

- `archive.Reducer` is the only view that collection and replay have of a venue.
- Each venue has its own archive format: `binance-depth-v1`, `bybit-orderbook-v1`, `okx-books-v1` and `bitget-books-v1`. The original messages are stored unchanged.
- Bybit, OKX and Bitget share the package `l2` for sides, clocks and epochs. Each keeps its message type and its sequence rule. The Binance format keeps its own code in `internal/book`.

## Consequences

- Good: a new venue adds a format and a rule, not a new collection loop.
- Good: every acceptance scenario of the archive runs for every format.
- Bad: there are two implementations of the book, `internal/book` and `l2`.

## Evidence

- [Archive decision, "Segments"](../decisions/archive.md), design review in issue #30.
- [internal/marketdata/formats](../../internal/marketdata/formats), [internal/marketdata/l2](../../internal/marketdata/l2/l2.go), PR #66, #67 and #84.
