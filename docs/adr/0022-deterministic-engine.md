# 0022. Keep the calculation deterministic and free of I/O

- Status: Accepted, implemented
- Date: 2026-12-08

## Context

The calculation must be testable with fixed inputs and a virtual clock, and its results must be repeatable.

## Options considered

The record names no alternative. The package comment gives the purpose: tests and the replay stand drive virtual time.

## Decision

- `internal/engine` takes book states and a clock and returns signal changes. It knows nothing of NATS, Redis, PostgreSQL or HTTP.
- One engine calculates one pair of venues, one preset and one size, in both directions.
- `internal/enginehost` runs all engines of a process in one goroutine. Books, the timer for expiry, refresh requests and changes of ownership pass through it one after the other.

## Consequences

- Good: no locks in the calculation, and the same input gives the same output.
- Bad: one process uses about one core for pricing and handled about 70 book states per second in the load test. More speed needs more processes ([0040](0040-static-partitions.md)) or cheaper pricing.

## Evidence

- [internal/engine/engine.go](../../internal/engine/engine.go), [internal/enginehost/host.go](../../internal/enginehost/host.go), [capacity](../operations/capacity.md), PR #61 and #62.
