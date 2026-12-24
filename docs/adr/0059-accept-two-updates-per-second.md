# 0059. Accept 2 updates per second and postpone faster processing

- Status: Accepted, implemented by [0060](0060-latest-state-slots.md)
- Date: 2026-12-24

## Context

The measurement of 2026-12-23 gave a ceiling of 2 updates per second in each of 40 markets. This is the floor of [0057](0057-load-profile.md). The goal of 5 was missed. Pricing and the commit for each event are the largest costs.

## Options considered

- Work towards 5 now: cheaper pricing, then faster consumers. Postponed. The measurement also says that the goal may be out of reach on 4 threads.
- Accept the floor and only protect the system against overload. Chosen.

## Decision

Two updates per second and market are enough for now. The first real prices come from periodic snapshots minutes apart ([0061](0061-real-prices-by-snapshots.md)), which is far below this rate. The task ends with one latest-state slot per market ([0060](0060-latest-state-slots.md)).

Postponed until a continuous price stream is needed: cheaper pricing, faster history and notifier consumers, and recovery from a burst within 60 seconds.

## Consequences

- Good: the work goes to database roles, deployment and real prices first.
- Bad: the test machine does not hold this rate reliably. On 2026-12-24 all five steps of 10 minutes failed, two of them without the change of 0060, because history fell behind by up to 35 seconds. Signals still reached clients well within the limit. Whether the change makes the backlog worse is undecided, and the cause is not known.
- Bad: after a burst of one minute, current signals returned only after 4 to 7 minutes. This stays so for now.

## Evidence

- [Capacity](../operations/capacity.md), comment of 2026-12-24 in issue #87, PR #95 and #97.
