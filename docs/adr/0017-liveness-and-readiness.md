# 0017. Separate liveness from readiness and leave optional stores out

- Status: Accepted, implemented
- Date: 2026-12-04 (native dependency checks), 2026-12-14 (archive left out)

## Context

An orchestrator restarts a process that is not alive and sends no traffic to one that is not ready. A failed database is no reason to restart a service.

## Options considered

- Let every configured dependency decide readiness. First used for the object store as well. The review of the archive design changed that: an archive outage must not stop the collection of books.
- Only dependencies without which the service cannot do its task. Chosen.

## Decision

- `GET /health` says that the process runs. `GET /ready` checks the critical dependencies at the same time, with one second in total, and the state of the service itself.
- Losing PostgreSQL makes the engine, the API and the notifier not ready. Losing NATS makes all four not ready. Losing Redis makes the engine and the API not ready.
- The object store and VictoriaMetrics do not change the readiness of `market-data`. Their failures appear on `GET /v1/archive/status`.

## Consequences

- Good: an outage does not cause restart loops, and collection goes on without the archive.
- Bad: somebody must watch the archive separately. In Compose the alert "Archive incomplete" does that; on Kubernetes nothing does yet (#89).

## Evidence

- [internal/service](../../internal/service/service.go), [smoke acceptance](../smoke.md), [archive decision, "Readiness"](../decisions/archive.md), PR #58 and #63.
