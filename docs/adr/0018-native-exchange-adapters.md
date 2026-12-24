# 0018. Write native exchange adapters instead of using CCXT

- Status: Accepted. The adapters that read recorded messages are implemented; the connection to an exchange is not
- Date: 2026-12-07

## Context

The archive must hold the exact input that produced a book, so that a replay can prove it. The adapter must therefore see every raw message with its sequence numbers.

CCXT is a widely used library with one interface for many exchanges. Its Go version 4.5.96 was evaluated.

## Options considered

- **CCXT Go.** Rejected as the source of the books. Its order book watcher builds the book internally: it hides the first sequence number of an update, turns prices into `float64` and gives no proof that the snapshot and the updates fit together. It also brings 20 further modules, among them code for other blockchains.
- **CCXT with its lower-level callback.** Rejected: this replaces its dispatch and is no longer the supported interface.
- **Own adapters** on `net/http` and `github.com/coder/websocket`. Chosen.

## Decision

Each venue has a small adapter for its own message format and sequence rules. The decision can be revisited if CCXT offers a supported raw input that passes the same fixtures.

## Consequences

- Good: prices stay exact, and a replay runs on the original messages.
- Bad: every venue needs its own rules, fixtures and care when the venue changes its protocol.
- Bad: no adapter has read a real exchange. Open points for a live connection are in #70.

## Evidence

- [Collector decision](../decisions/collector.md), PR #59.
- [internal/marketdata](../../internal/marketdata), [internal/book](../../internal/book).
