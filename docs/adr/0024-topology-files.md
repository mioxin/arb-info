# 0024. Describe markets, presets and fees in one strict file

- Status: Accepted, implemented
- Date: 2026-12-14; strict decoding and the source of fees 2026-12-22

## Context

The engine and the API must agree on markets, sizes, fees and presets. A **preset** is a named set of fees and costs. If the API knew other presets than the engine, a client could ask for a view that nobody calculates.

## Options considered

- Separate settings for the engine and the API. Not chosen: the design review asked for one source, so that the API can answer 400 for an unknown preset or size.
- One file read by both. Chosen.

## Decision

- `TOPOLOGY_FILE` names a JSON file with the markets, venues, presets, sizes and freshness limits. One engine is created for each pair of venues, preset and size.
- An unknown field stops the service at start, so a misspelled setting is not silently ignored.
- Every preset names the source of its fees and the day of the last review. The API shows both.
- The partitions file ([0040](0040-static-partitions.md)) is decoded with the same rule.

## Consequences

- Good: a wrong file fails at start, not during the calculation.
- Bad: a change needs a restart of the engines and the API with the same file. Nothing checks that both read the same version.
- Difference: the feeds file of `market-data` (`MARKET_FEEDS`) ignores unknown fields. It checks only required and known values.

## Evidence

- [internal/topology/topology.go](../../internal/topology/topology.go), [deploy/topology/demo.json](../../deploy/topology/demo.json), finding 7 in issue #22, PR #62 and #81.
- `LoadFeeds` in [internal/marketdata/app.go](../../internal/marketdata/app.go).
