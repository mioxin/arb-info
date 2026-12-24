# 0010. Use plain PostgreSQL for structured data

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

The system stores accounts, rules, partition ownership, deliveries and the evidence of each signal. It also produces a numeric series per market and second.

## Options considered

- PostgreSQL with a time series extension for everything. Not chosen. The numeric series go to VictoriaMetrics instead ([0011](0011-victoriametrics-for-market-series.md)). The reason was not recorded.
- Plain PostgreSQL for structured data. Chosen.

## Decision

PostgreSQL 17 without an extension holds everything that needs transactions, uniqueness or relations. Old rows are deleted by the services in batches, not by dropping partitions of a table.

## Consequences

- Good: an effect and the position in the stream commit in one transaction ([0026](0026-stored-stream-offset.md)). Ownership and the choice of the notifier's leader use the same database.
- Bad: without PostgreSQL the engine, the API and the notifier are not ready.
- Bad: one durable commit per event is the largest cost of history and the notifier ([capacity](../operations/capacity.md)).

## Evidence

- [compose.yaml](../../compose.yaml), [migrations](../../migrations), commit `a9b15d6`.
