# 0029. Keep detailed signal history for 30 days

- Status: Superseded by [0062](0062-history-for-7-days.md)
- Date: 2026-12-14

## Context

Stored revisions ([0028](0028-material-history.md)) grow without a limit unless old ones are deleted.

## Options considered

The record names no alternative, and the reason for this period was not recorded.

## Decision

The consumer host deletes old episodes, events and gaps in batches. The first period was 30 days, the same as for the market series.

## Consequences

- Good: the size of the database is limited.
- Bad: the later measurement extrapolated 95 to 490 GB for the period, depending on how often signals open and close ([capacity](../operations/capacity.md)).

## Evidence

- [Lifecycle decision, "History"](../decisions/lifecycle.md), [internal/lifecycle/engine.go](../../internal/lifecycle/engine.go), PR #62.
