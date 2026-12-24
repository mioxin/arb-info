# 0061. Read the first real prices by periodic snapshots

- Status: Accepted, not implemented yet (#96)
- Date: 2026-12-24

## Context

All results so far use generated data. Real prices are needed from at least two of the candidate venues, with few requests to each.

## Options considered

- A continuous stream of book changes. Not part of this step.
- One request per market at fixed intervals. Chosen.

The issue does not say why snapshots come before a stream. It notes that the number of requests is far below the published limits.

## Decision

- One round every 3 minutes by default. The interval can be set, but never below 1 minute.
- All venues are asked at the same moment, so that the prices of one comparison belong together.
- A venue that refuses requests is left alone for as long as it asks, or with growing pauses. There are no immediate retries.
- The time of receipt is never shown as the time of the exchange.
- Real and generated prices are never mixed in one deployment. Automatic checks never contact a venue.

## Consequences

- Good: the load is far below the measured ceiling ([0059](0059-accept-two-updates-per-second.md)).
- Bad: an opportunity shorter than the interval can be missed.
- Open: the freshness limits must be chosen from recordings, and at least one real asset must be verified ([0003](0003-verified-asset-identity.md)).

## Evidence

- Issue #96. No code exists yet.
