# 0028. Store only material changes of a signal

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

Every update of a book gives a new revision of a signal. Most of them hardly differ from the one before.

## Options considered

- Store every revision. Rejected in the design review: history is meant for the life of a signal and its material changes, not for every tick.
- Store material changes and keep a summary of the episode. Chosen.

## Decision

History stores a revision when at least one of these is true:

- it is the first one that history sees of the episode;
- it is a withdrawal;
- the fill changed between full and partial;
- the net profit moved by at least 10 % or changed its sign;
- 5 seconds have passed since the last stored revision.

The row of the episode always holds the last revision, its time and its end. A stored revision contains the book levels and cash flows it was calculated from.

## Consequences

- Good: a stored revision can be recalculated after the book archive has expired.
- Bad: missing revision numbers are normal. Only the table of gaps shows real losses.
- Bad: signals that open and close all the time are stored in full. This took 674 MB per hour at 1 update per second, against 132 MB with steady signals at 2 ([capacity](../operations/capacity.md)).

## Evidence

- [Lifecycle decision, "History"](../decisions/lifecycle.md), findings 3 and 4 in issue #22.
- [internal/history/history.go](../../internal/history/history.go), PR #62.
