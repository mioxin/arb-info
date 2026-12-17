# Notifier (stage 10, epic #39)

Status: part 1 (task #40, PR A) implemented: schema, the `arb_notifier` role, the fenced lifecycle consumer, rule evaluation and the delivery outbox. Telegram sending, bindings and the channel follow in part 2 (PR B), which extends this record with the sender, the state machines and the rollback procedure. The contract is in `docs/contracts/v1/README.md`, "Notifier".

## Part 1 decisions

- **Own durable, single leader.** The notifier consumes the lifecycle stream on its own durable `notifier` through the shared fenced-offset transaction (`internal/signals/fenced`). One process leads at a time, through a PostgreSQL session advisory lock on a dedicated connection with TCP keepalives and `idle_session_timeout = 5s`. A term whose last successful liveness check started more than 2.5 s ago is stale. A stale term makes work wait; only a failed check ends the term. `arb_notifier` sessions carry `idle_in_transaction_session_timeout` and `statement_timeout` of 5 s, both as role defaults and in the pool, so a frozen leader cannot hold the offset row lock for longer than that.
- **The durable is bound, never updated, and checked.** An existing durable keeps its delivery policy, for example one an operator recreated from an earlier start sequence. Its ack policy, `MaxAckPending`, filter subjects and `AckWait` must match the configuration the notifier creates; otherwise the leader refuses to start its term and names the fix (`nats consumer rm SIGNALS notifier`; the next term recreates it). The statement timeout (`CONSUMER_ACK_WAIT`/3), the attempt timeout and the failover bound all depend on `AckWait`, and the in-order fenced consumer needs one pending message.
- **Replay guard.** Episode revisions and the closed flag are facts of the stream. The guard (`revision <= last_revision`) and the closed check therefore apply to stored state of any rule version. A rule edit only resets the threshold position. A rewound durable can then neither re-alert nor reopen a withdrawn episode after an edit. `replay_guarded` on `/status` counts upserts that the guard stopped for at least one rule.
- **`/status`** is served on the service port, outside `/v1/`, without authentication: keep it off the public ingress. Per-state delivery counts scan the delivery log, so they are cached for 5 s.

## Deviations from the stage 10 plan

| Plan | Implemented | Reason |
| --- | --- | --- |
| `notify_deliveries` columns as listed | adds `payload_revision` | A later upsert refreshes an unsent delivery's content and expiry only from a newer revision, so a replayed older upsert never rewinds them. |
| The sweep belongs to the sender (PR B) | The classifying sweep (`superseded`, `revoked`, `suppressed`, `expired`) runs in part 1 on the 250 ms outbox tick | Deliveries must end honestly while nothing sends them, and the "rule deleted in flight" acceptance test needs it. The crash sweep of stale `sending` rows (`→ unknown`) comes with the sender in PR B, since part 1 never writes `sending`; its partial index is already in 00007. |
| Sweep locking unspecified | Verdicts are computed without locks; only a batch of classified rows is locked (`SKIP LOCKED`) and rechecked on its current version | Sendable rows are never locked, so a sender's claim never waits behind the sweep, and an expiry refreshed concurrently wins. |
| Retention: deliveries, closed rule state, removed memberships | also stream-gap rows older than 30 days; membership retention comes with memberships in PR B | The gap table only grows; 30 days matches the delivery log. |
| Retention of rule state | only closed rows, never open rows by age | An open row may be a live armed episode, and pruning it would re-alert. An open row whose withdrawal was lost (or whose rule was purged) stays until its partition's next epoch raise closes it, which is a slow and bounded leak. |
| `notify_rule_state` key `(rule_id, episode_id)` | `(episode_id, rule_id)` | Every query on the table filters by episode; the key now serves the per-upsert lookup and the withdrawal close. |
| `arb_app`: SELECT, INSERT, UPDATE of admin columns on `telegram_settings` | no INSERT | The migration seeds the singleton row, so the API only updates its own columns. This is stricter than the matrix. |
| `arb_app` privileges start from nothing on the new tables | also no privileges on their identity sequences | 00002's default privileges grant sequence USAGE as well. Identity inserts need no sequence privilege. |
| Wake the sender after every successful `Tx` | wake only after a commit that inserted or refreshed a delivery | Narrower, and still strictly after the commit: other commits change nothing to send. |
