# 0052. Run the pull request checks locally with one command

- Status: Accepted, implemented
- Date: 2026-12-21

## Context

The checks of a pull request are spread over several workflows. A failure that shows up only there costs a long round trip.

## Options considered

- Repeat tool versions in the local script. Not chosen: they would drift away from the workflows.
- Read the versions from the workflow files. Chosen.

## Decision

- `make ci-quick` runs vet, unit tests with the race detector, the vulnerability check of Go code and a check of whitespace.
- `make ci-local` runs everything that the workflows run on a pull request, one step after the other.
- The script stops if a workflow calls a `make` target that it does not know.

## Consequences

- Good: a new check in a workflow cannot be forgotten locally.
- Bad: the full run is long and needs Docker and the scanners.
- Bad: it checks the working tree, while the workflows check the pushed commit. The script warns about changes that are not committed.

## Evidence

- [qa/ci-local.sh](../../qa/ci-local.sh), [Makefile](../../Makefile), PR #78.
