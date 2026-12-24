# 0016. Accept the system with real processes and disposable stores

- Status: Accepted, implemented
- Date: 2026-12-02

## Context

The hard faults of this system lie between processes: a lost acknowledgement, a frozen leader, a restarted store. Unit tests alone do not show them.

## Options considered

The record does not compare this with another way of testing.

## Decision

- Each area has a `make qa-*` target. Most of them start real NATS, PostgreSQL, Redis or object storage in containers and run the real service binaries.
- A verifier program (`cmd/*-verify`) creates the faults: it stops containers, freezes processes, revokes logins and sends old messages.
- Expected results are written independently of the code, for example hand-calculated books and prices.
- External systems are replaced by doubles: synthetic feeds ([0038](0038-synthetic-feeds.md)) and a Telegram double ([0050](0050-telegram-double.md)).
- Stacks are thrown away after the run. Evidence with the revision and the results is kept.
- Every target runs on pull requests to `dev`.

## Consequences

- Good: the scenarios found product faults that other tests had missed, for example messages delivered out of order (PR #62) and a stalled consumer (PR #85).
- Bad: a full run takes minutes and needs Docker.
- Bad: doubles prove nothing about the real exchange. Telegram was also checked live once.

## Evidence

- [Makefile](../../Makefile), [qa](../../qa), [internal/qaproc](../../internal/qaproc/qaproc.go), [smoke acceptance](../smoke.md), [.github/workflows](../../.github/workflows).
