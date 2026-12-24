# 0047. Give the notifier its own database role

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

All services used the role `arb_app`, which can read and write almost every table. The notifier talks to an outside service and needs only a few tables.

## Options considered

- Keep the shared role. Rejected: the notifier could then read password hashes and change grants.
- An own role with a list of exact rights. Chosen.

## Decision

- The notifier logs in as `arb_notifier`. Migration 00007 grants it single rights per table and column, and limits the rights of `arb_app` on the notifier tables.
- A step before the migrations creates the role. It can be repeated and also works for a database that existed before.
- Tests check the rights in both directions.

## Consequences

- Good: a notifier that was taken over cannot read password, session or key hashes.
- Bad: it can still write any row to the audit table.
- The engine and the API still share `arb_app`. [0063](0063-direct-postgresql-with-roles.md) covers both points.

## Evidence

- [migrations](../../migrations) (00007), [provision-roles.sql](../../deploy/compose/provision-roles.sql), issue #39, PR #77.
- The access decision still says that the notifier shares `arb_app`. Issue #65 corrects this.
