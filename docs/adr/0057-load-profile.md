# 0057. Fix the load and the pass rules before measuring

- Status: Accepted, implemented; the 24-hour run has no mode yet
- Date: 2026-12-23

## Context

A capacity number means little without its load, its machine and its rules. Rules that are chosen after the result prove nothing.

## Options considered

The record names no alternative.

## Decision

- `qa/load/profile.yaml` holds the input, the steps and the pass rules. Every field is required, and an unknown field is an error.
- The load rises from 2 to 10 updates per second and market. The **floor** is 2: below it the two legs of a signal are often too far apart. The **goal** is 5 with 30 % of the CPU free.
- 95 % of the signals must reach a client within 800 ms after the exchange time.
- A short functional run is part of the pull request checks. It judges losses and restarts, not speed.

## Consequences

- Good: each result names its revision, load, machine and clock.
- Bad: one workstation cannot prove real networks, the production hardware or real exchange data.

## Evidence

- [Load targets](../operations/targets.md), [load runs](../operations/load-runs.md), [qa/load/profile.yaml](../../qa/load/profile.yaml), `make qa-load`, PR #92 and #94.
