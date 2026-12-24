# 0062. Keep detailed signal history for 7 days

- Status: Accepted, implemented
- Date: 2026-12-24

## Context

[0029](0029-history-for-30-days.md) set 30 days. The measurement then extrapolated 95 to 490 GB of database for that time, depending on how often signals open and close. The period was chosen again on the basis of these sizes ([capacity, "Storage"](../operations/capacity.md)).

## Options considered

| Period | Estimated size of the database | Result |
| --- | --- | --- |
| 7 days | about 22 to 113 GB | Chosen |
| 14 days | about 45 to 230 GB | Not chosen |
| 30 days | about 95 to 490 GB | Not chosen, the earlier period |

All sizes extrapolate a few hours of measurement and are not upper bounds. They include the deliveries of the notifier, which stay for 30 days, so the real need is somewhat higher. Storage size is the only recorded ground.

## Decision

Detailed signal history (episodes, stored revisions and gaps) is kept for 7 days. The market series in VictoriaMetrics and the log of deliveries keep their 30 days.

## Consequences

- Good: a smaller database, and less to restore after a loss.
- Bad: a signal older than a week cannot be looked up.

## Evidence

- [Capacity, "Storage"](../operations/capacity.md), issue #87, PR #97.
- `Retention` in [internal/lifecycle/engine.go](../../internal/lifecycle/engine.go). All periods: [limits](../reference/limits.md#retention).
