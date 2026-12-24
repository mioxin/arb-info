# 0056. Page through history with a cursor and separate connections

- Status: Accepted, implemented
- Date: 2026-12-22

## Context

History grows while a user reads it, and a page of it can be slow. The same database also checks the credentials of every request.

## Options considered

The record names no alternative. Page numbers would shift when new rows arrive; this reason is a reconstruction from the code, not a record.

## Decision

- `GET /v1/history` returns the newest rows first and a token for the next page. The token holds the position of the last row, and clients treat it as opaque.
- Long lists (history and deliveries) use their own pool of 4 connections with a time limit of 5 seconds per query.

## Consequences

- Good: new rows do not shift the pages.
- Good: slow lists cannot take the connections that the credential checks need.
- Bad: a user cannot jump to a page by number.
- Bad: one replica can use up to 13 connections: 8 for requests, 4 for lists and 1 for the check of streams.

## Evidence

- [Contract, "Reads"](../contracts/v1/README.md), [access decision, "Compatibility"](../decisions/access.md).
- [internal/api/history.go](../../internal/api/history.go), PR #81.
