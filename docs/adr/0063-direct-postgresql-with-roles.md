# 0063. Connect services to PostgreSQL directly, with one role each

- Status: Accepted, not implemented yet (#65, #72)
- Date: 2026-12-24

## Context

The engine and the API share the role `arb_app`, which can read and write almost every table. An engine that was taken over could read password hashes and create an admin invitation. The operator tool `partitionctl` uses the same role, so the audit cannot tell an operator from an engine.

## Options considered

- A **data gateway**, a service that alone talks to the database and serves the others. Rejected: PostgreSQL itself can enforce the borders. A second argument is reconstructed from the design and was not recorded: a gateway would stand between the services and transactions of several steps, such as offset, fence and effect ([0026](0026-stored-stream-offset.md), [0041](0041-epoch-fence.md)).
- Keep the shared role. Rejected for the risks above.
- Direct connections with a role for each service. Chosen.

## Decision

- Every table has one owning service. A table that a second service writes is a listed exception with a reason.
- Each service and the operator tool have their own role and password.
- New tables carry no default rights. Each migration grants what is needed.
- The notifier writes to the audit only through a restricted database function.
- A test connects as every role and compares its rights on every table with the list.

## Consequences

- Good: no extra service that can fail, and transactions stay simple.
- Good: a service that was taken over reaches only its own tables.
- Bad: every new table needs an owner and grants, or the test fails.
- Bad: services still share one database and its schema, so a change of a table can affect two of them.

## Evidence

- Issues #65 and #72. Today's rights: [migrations](../../migrations) (00002, 00004, 00005 and 00007).
- The first step was [0047](0047-notifier-database-role.md).
