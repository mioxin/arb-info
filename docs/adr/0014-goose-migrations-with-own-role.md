# 0014. Change the schema only by numbered migrations under a separate role

- Status: Accepted, implemented
- Date: 2026-12-01; the separate roles 2026-12-07

## Context

The database schema changes with the code. A service that can change the schema could also destroy it after a break-in or a bug.

## Options considered

- One login for migrations and services. This was the first version. A review of stage 2 replaced it.
- A migration role that owns the schema, and runtime roles without that right. Chosen.

The reason for goose over another migration tool was not recorded.

## Decision

- Migrations are plain SQL files with a number, applied by goose in a one-shot container.
- `arb_migrate` owns the schema `arb` and the migration ledger. The services log in with roles that cannot create or change objects.
- Roles added after the first start of a database are created by `provision-roles`, an idempotent step with superuser rights that runs before every migration.

## Consequences

- Good: a service cannot alter the schema.
- Good: `check-migrations.sh` tests a fresh database, an upgrade and a rollback.
- Bad: every deployment needs the provisioning step before the migration.
- Bad: volumes from the time of the single login need a manual repair or a new start.

## Evidence

- [Local stack](../../deploy/compose/README.md), [migrations](../../migrations), [provision-roles.sql](../../deploy/compose/provision-roles.sql), [check-migrations.sh](../../deploy/compose/check-migrations.sh), PR #58 and #77.
