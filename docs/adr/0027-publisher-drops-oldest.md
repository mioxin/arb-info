# 0027. Drop the oldest signal change when the broker is slow

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

The engine calculates faster than a broken or slow broker accepts messages. The calculation must not wait, and memory is limited.

## Options considered

- Drop the newest change when the queue is full. Rejected in the design review: the queue would keep old revisions.
- Send again after a failure. Rejected: a later revision replaces the lost one, and `expires_at_ms` limits how long an old signal stays visible.
- Drop the oldest change and record the loss. Chosen.

## Decision

- The publisher has a queue of 1,024 changes. When it is full, the oldest one is dropped.
- A failed send is not repeated. The connection does not buffer messages while it is broken.
- The publisher reports the time and number of failures. History stores them as a gap of the kind `publish`.

## Consequences

- Good: an outage of the broker never delays the calculation and never releases old messages later.
- Bad: a lost withdrawal stays unknown to readers until the signal expires.
- Bad: a gap that is still open when the process is killed is not recorded.

## Evidence

- [Lifecycle decision, "Engine host and publication"](../decisions/lifecycle.md), finding 13 in issue #22.
- [internal/signals/publisher.go](../../internal/signals/publisher.go), PR #62.
