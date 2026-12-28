# 0011. Keep per-second market series in VictoriaMetrics

- Status: Accepted, implemented for market series
- Date: 2026-12-01 (store), 2026-12-15 (series and push)

## Context

Charts need the best prices, the spread and the depth of every market once a second for 30 days.

## Options considered

- PostgreSQL with a time series extension: see [0010](0010-postgresql-without-time-series-extension.md). The reason for VictoriaMetrics was not recorded.
- For writing: a client library, or a plain HTTP request. The request was chosen, because the import endpoint is documented and needs no library.

## Decision

- `market-data` takes one sample per market and second and pushes a batch every second to `/api/v1/import/prometheus`. The store keeps 30 days.
- Labels are only `exchange` and `instrument`. The number of `arb_l2_*` series is the number of markets times 6.
- Prices are written only while the book is ready. `arb_l2_ready` is written every second as 0 or 1.
- The values are numeric and serve charts only. Money stays decimal elsewhere.
- A failed push drops its batch. Nothing accumulates.

## Consequences

- Good: a sample equals the replayed book at the same second, which `make qa-replay` checks.
- Good: an outage of the store does not stop collection.
- Bad: a failed push leaves a hole in the series.
- Bad: the push serves market series only. The services show their own metrics at [`/metrics`](../reference/metrics.md), and nothing collects them yet (#89).

## Evidence

- [Archive decision, "Metrics"](../decisions/archive.md), [internal/marketmetrics/metrics.go](../../internal/marketmetrics/metrics.go), [compose.yaml](../../compose.yaml), PR #63.
