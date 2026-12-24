# 0008. Write four Go services in one module

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

Collecting data, calculating, serving clients and sending notifications have different loads, failures and secrets.

## Options considered

The record names no alternative language or service split. The reason for Go was not recorded.

## Decision

One repository and one Go module with four services:

| Service | Task |
| --- | --- |
| `market-data` | Order books, book archive, market series |
| `arbitrage-engine` | Calculation, signal lifecycle, writing history and the current projection |
| `api` | REST, WebSocket, accounts, keys, settings, rules |
| `notifier` | Alert rules and Telegram |

There is no separate service for each venue, strategy or store. HTTP routing uses the `ServeMux` of the standard library.

[0044](0044-notifier-single-leader.md) describes why the notifier reads the signals separately from history.

## Consequences

- Good: a stopped notifier does not stop the calculation. Only the notifier holds the Telegram token ([0055](0055-api-never-calls-telegram.md)).
- Good: shared code and generated queries are compiled together.
- Bad: engines and lifecycle consumers must be upgraded together ([0041](0041-epoch-fence.md)).
- Bad: three services share one PostgreSQL database ([0063](0063-direct-postgresql-with-roles.md)).

## Evidence

- Commit `c8f7901`, [cmd](../../cmd), [go.mod](../../go.mod), [build instructions](../build.md).
