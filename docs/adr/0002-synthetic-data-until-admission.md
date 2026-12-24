# 0002. Use synthetic data until a venue is admitted

- Status: Accepted, implemented
- Date: 2026-11-30

## Context

A public market data endpoint is technically open to everyone. That does not give the right to collect, store, process or redistribute its data. The terms of the four candidate venues (Binance, Bybit, OKX, Bitget) were reviewed for each planned use. No use was clearly permitted.

## Options considered

- Connect to public endpoints at once. Not chosen: the review left every use unresolved or in need of written permission.
- Build and accept everything on locally authored data. Chosen.

## Decision

No venue is admitted. The catalog says `mode: synthetic_only` with an empty `approved_live_venues`. `market-data` refuses a feeds file whose mode is not `synthetic`. Live signals need two admitted venues with a verified common asset and permission for the delivery channel.

## Consequences

- Good: development and acceptance do not depend on permissions.
- Bad: time from an exchange, real clocks, depth and message rates are not measured. Every result is labelled synthetic.
- [0061](0061-real-prices-by-snapshots.md) plans the first real prices. It requires that the catalog and the admission document state the enabled venues and the evidence as it is.

## Evidence

- [Market admission](../market-admission.md), [catalog.yaml](../../catalog.yaml), PR #54.
- `LoadFeeds` in [internal/marketdata/app.go](../../internal/marketdata/app.go).
