# 0054. Let the browser detect a silent connection by asking for the time

- Status: Accepted, implemented
- Date: 2026-12-22

## Context

A connection can die without a message to the browser. A quiet market also sends nothing. The page cannot tell the two apart by waiting.

## Options considered

- Treat silence as a failure. Rejected: a quiet market would cause new connections all the time.
- Ask the server for its time and combine both signs. Chosen.

## Decision

- The page asks `GET /v1/clock` every 5 seconds.
- Three failed answers in a row and 10 seconds without a message mean that the stream is lost. The page then connects again.
- While the stream is not live, rows are marked as out of date. Expired rows disappear by the clock of the server.
- New connections are tried with growing, random pauses of at most 30 seconds.

## Consequences

- Good: a dead connection is found after at most 20 seconds.
- Good: a wrong clock on the user's computer does not keep old signals visible.
- Bad: every open page sends one small request every 5 seconds.

## Evidence

- [Web decision, "Silent connections"](../decisions/web.md), [frontend/src/stream.ts](../../frontend/src/stream.ts), [frontend/src/clock.ts](../../frontend/src/clock.ts), PR #83.
