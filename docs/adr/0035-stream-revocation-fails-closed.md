# 0035. Close open streams when access ends or cannot be checked

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

A normal request is checked each time. A WebSocket stays open for hours, so a revoked user would go on receiving signals.

## Options considered

- Notifications from PostgreSQL (`LISTEN/NOTIFY`). Rejected in the design review: a regular check alone meets the time limit.
- Keep streams open while the database is down. Rejected: a revocation could not take effect.
- Check all open streams regularly and close them in doubt. Chosen.

## Decision

- The contract promises that a stream closes within 5 seconds after its access ends.
- Each replica checks all its streams with one query per second, over a connection of its own. A revoked stream is closed with code 4401.
- If the last successful check started more than 2.5 seconds ago, the stream is closed with code 1011. One failed check is tolerated.
- An account can have at most 5 open streams.

## Consequences

- Good: measured on a second replica, a revoked stream closed after 0.70 to 0.84 seconds.
- Bad: an outage of PostgreSQL disconnects all clients after about 3 seconds.

## Evidence

- [Access decision, "Revocation of open WebSockets"](../decisions/access.md), finding 5 in issue #35. The first values there were 2 and 4 seconds.
- [internal/access/streams.go](../../internal/access/streams.go), PR #64 and #75.
