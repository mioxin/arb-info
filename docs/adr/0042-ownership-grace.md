# 0042. Stop an engine that cannot confirm its ownership

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

An engine that loses PostgreSQL cannot know whether somebody has moved its partitions. It also cannot tell whether only it is cut off or everyone.

## Options considered

- Go on calculating without the database. Rejected: two engines could then write the same partition.
- Go on for a limited time and then stop. Chosen.

## Decision

The engine checks its rows every second. After `OWNERSHIP_GRACE` (60 seconds by default) without a successful check it stops all partitions and consumers and is no longer ready. When PostgreSQL returns, it claims its rows again under new epochs.

The record calls the 60 seconds a default that can be changed for each deployment.

## Consequences

- Good: a short outage of the database does not stop the signals.
- Good: a cut-off engine becomes silent within a known time.
- Bad: an outage of PostgreSQL longer than the grace stops all signals. Availability is given up so that a partition never has two writers.

## Evidence

- [Partitions decision, "Engine runtime"](../decisions/partitions.md), [internal/lifecycle](../../internal/lifecycle), scenarios 5b and 9 of `make qa-coverage`, PR #73.
