# 0006. Model a signal as an episode with revisions

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

An opportunity appears, changes with every price update and ends. Messages about it can be repeated, lost or arrive late. A reader must know which state is the newest, and whether a new opportunity continues the old one.

## Options considered

- One ID per direction and time. A design review rejected the first form of it: IDs from several engines or restarts could be equal, and later events would be dropped as duplicates.
- An episode with a revision number. Chosen.

## Decision

- An **episode** is one uninterrupted life of an opportunity. Its first message has revision 1, each change raises the revision.
- A withdrawal is the last revision and carries a reason: `stale_book`, `invalid_book`, `no_opportunity` or `market_unavailable`. After it the episode never returns. A new occurrence is a new episode.
- An upsert always holds the complete signal, not a difference.
- The episode ID starts with the ownership epoch, the partition, the preset and the size, so it is unique across engines and restarts.
- Consumers remove duplicates by `(episode_id, revision)`.

## Consequences

- Good: repeated and older messages are harmless.
- Good: a lost upsert is repaired by the next one.
- Bad: each update of either leg gives a new revision, so the number of events grows with the update rate.

## Evidence

- [Contract, "Wire formats"](../contracts/v1/README.md), [lifecycle decision, "Identity and subjects"](../decisions/lifecycle.md), finding 1 of the design review in issue #22.
- [internal/engine/engine.go](../../internal/engine/engine.go), `InstancesFor` in [internal/topology/topology.go](../../internal/topology/topology.go).
