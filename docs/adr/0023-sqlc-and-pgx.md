# 0023. Generate database code from SQL with sqlc

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

The services depend on exact SQL: locks, conditional updates and batches. A typing error in a query or a wrong column type should be found before the program runs.

## Options considered

The record fixes `pgx` with `sqlc` and compares them with nothing else. The reason was not recorded.

## Decision

- Queries are written as SQL files in `db/`. `sqlc` 1.31.1 turns them into Go functions for the `pgx/v5` driver.
- `sqlc` runs from a container image fixed by its digest (`make sqlc`). It is not a dependency of the Go module.
- The generated code is committed. A pull request fails if `make sqlc` changes it.

## Consequences

- Good: the SQL that runs is the SQL that was written and reviewed.
- Good: queries are checked against the migrations when the code is generated.
- Bad: a change of a query needs an extra step and Docker.

## Evidence

- [sqlc.yaml](../../sqlc.yaml), [db](../../db), [qa/sqlc.sh](../../qa/sqlc.sh), [lifecycle decision, "Libraries"](../decisions/lifecycle.md), PR #62.
