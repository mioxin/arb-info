# Notifier (stage 10, epic #39)

Status: task #40 implemented. Part 1 (PR A): schema, the `arb_notifier` role, the fenced lifecycle consumer, rule evaluation and the delivery outbox. Part 2 (PR B): the Telegram sender, bindings, the update poller and the private channel. Part 3 (PR C2, task #41): the notify endpoints of the API. The delivery faults, the channel and a failover are measured below (task #43); two live runs confirmed the notifier against Telegram itself, the second with a person ("Guided live run" below). The contract is in `docs/contracts/v1/README.md`, "Notifier".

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
| The notifier inserts its audit rows itself | since migration 00009 it calls `arb.record_notifier_audit`, and has no right on `access_audit` | The function accepts only the notifier's own actions and derives the actor from the action, so a taken-over notifier cannot forge the rows of an admin or of the API. |
| Wake the sender after every successful `Tx` | wake only after a commit that inserted or refreshed a delivery | Narrower, and still strictly after the commit: other commits change nothing to send. |

The two `arb_app` rows describe migration 00007. Since migration 00009 the API logs in as `arb_api` with the same rights on the notifier's tables, and `arb_app`, now the engine's role alone, has none. The current rights are in `db/privileges.md`.

## Part 2: the Telegram side (PR B)

### Decisions (D1–D5 of the stage 10 plan)

- **D1, one leader for everything Telegram.** The leader that holds the advisory lock also runs the sender, the update poller, the token and rights checks and the membership reconciler, under the same errgroup as the consumer. Telegram allows one `getUpdates` caller per bot and rate-limits per bot, so a second active process would only collide. When the term ends, the sender waits for its workers before the next election, so a new term never finds orphan sends. Every Telegram call waits while the term is stale (`Lease.Valid`), and stops while the sender is halted.
- **D2, PostgreSQL outbox.** The consumer only inserts deliveries. One dispatcher reads due deliveries without claiming them (the oldest per chat), takes the rate limits, and hands each row to a bounded worker pool (`SENDER_WORKERS`, default 6, 4–8). A worker claims its one row with a conditional `UPDATE` that re-checks every send condition (rule and version, expiry with the minimum remaining validity, grant, account, binding to the same chat or channel with rights, running sender, send-time suppression). Right before the call it re-checks the term, the sender and the validity in Go. The outcome write is fenced on `(state = 'sending', attempts, attempt_started_at)`, so a stale writer changes nothing. Nothing is `sent` without Telegram's `message_id`, and an `unknown` send is never repeated.
- **D3, rules** are unchanged from part 1. Send-time suppression completes them: a pending delivery is suppressed when another delivery of the same rule and route was attempted (`sending`, `sent`, `unknown`) within `min_interval_s`.
- **D4, identities.**
  - Binding: a deep link `/start <token>` in a private chat (`from.id == chat.id`) consumes a single-use token of an enabled user with the `bot` grant, atomically. A Telegram account bound to another platform user is refused (audited as `telegram.bind_refused`). Binding a new account replaces the user's old one (audited as `telegram.bind` with the previous account), and the reconciler removes the old account from the channel. A typed chat ID is never accepted.
  - Updates arrive by long polling (`message`, `chat_join_request`, `chat_member`), one handler at a time. Delivery is at least once and handlers are idempotent. No local offset is kept: Telegram keeps the confirmed offset.
  - Channel: per-user join-request links, approved only for the configured channel, the account of an issued membership row and its link, while the user holds the `channel` grant with that account bound. A row becomes `member` only after Telegram confirms the approval.
- **D5, test double.** `internal/notify/telegramtest` is a Bot API fake with fault injection (status and description, `retry_after`, a lost response that still takes effect, delays, raw results, faults that persist until cleared). It records every call with its text and the per-chat concurrency. `cmd/telegram-fake` serves it on loopback only. The client library is `github.com/go-telegram/bot` v1.32.0 (no dependencies, typed errors, `WithServerURL`, `WithHTTPClient`, `WithErrorsHandler`, no hidden retries), behind the narrow `telegram.Bot` interface.

### Delivery state machine

| From | Event | To |
| --- | --- | --- |
| (insert) | a threshold crossing committed by the consumer | `pending` |
| `pending`, `retry_wait` | the episode is withdrawn, its epoch closed, or the value falls below the re-arm level (consumer transaction) | `superseded` |
| `pending`, `retry_wait` | sweep: the rule was deleted, disabled or edited | `superseded` |
| `pending`, `retry_wait` | sweep: the owner lost `bot`, was disabled, or has no active binding; or the channel is unset or `rights_ok = false` | `revoked` |
| `pending`, `retry_wait` | sweep: another delivery of the same rule and route was attempted within `min_interval_s` | `suppressed` |
| `pending`, `retry_wait` | sweep: `expires_at_ms ≤ now + min_remaining_ms` (the consumer refreshes the expiry while the opportunity lives) | `expired` |
| `pending`, `retry_wait` | sweep: due with 5 attempts spent (a `retry_wait` row once its backoff, at most 30 s, has passed) | `failed` (`retries_exhausted`) |
| `pending`, `retry_wait` | single-row claim after the rate limits | `sending` |
| `sending` | the term is stale or the sender halted right before the call | `pending`, attempt returned |
| `sending` | validity ran out right before the call | `expired`, no call |
| `sending` | `ok: true` with a `message_id` | `sent` (`message_id`, `sent_at`, `latency_ms = sent_at − calculated_at_ms`) |
| `sending` | 429 with `retry_after` | always `retry_wait` at `now + retry_after + jitter`; the chat pauses, and three 429s in 10 s pause every chat |
| `sending` | a transport error before the request was written | `retry_wait`, backoff 1 s doubling to 30 s; `pending` with the attempt returned when the term ended during the call |
| `sending` | 401 or 404 (token revoked or wrong) | `pending`, attempt returned; the sender halts |
| `sending` | 403 | `failed` (`bot_blocked`); a personal binding becomes `blocked`, the channel gets `rights_ok = false` |
| `sending` | another 4xx (bad request, not enough rights, chat not found) | `failed`; missing rights or an unknown channel set `rights_ok = false`; a personal chat that is not found blocks the binding, as a 403 does |
| `sending` | an error after the request was written, a 5xx, an unparsable answer, or `ok: true` without `message_id` | `unknown`, never resent |
| `sending` | sweep: older than the 10 s send timeout plus the 7 s overlap bound | `unknown` |

Rate limits are kept in the leader's memory: 25 messages per second globally, one per second per private chat, 20 per minute for the channel, at most 10,000 chat limiters with idle eviction. They are taken before the claim, never while a row is `sending`. A chat that is not ready is skipped, so it never blocks other chats, and a chat has at most one send in flight. Candidates are the oldest due row of each chat (`DISTINCT ON`), which gives per-chat order and never locks rows; its costs at MVP scale are a sort of all due rows every 250 ms, and, when more than 50 chats are due but not ready (a channel at one per 3 s, a chat paused by a 429), ready chats beyond the batch wait for the next tick.

The membership side shares these limits: every Bot API call it makes (approvals, member checks, links, bans) waits for a global token and any global 429 pause, and for a proven term and a running sender; a 429 it receives pauses that chat. `/start` replies also take the private chat's per-chat limit and in-flight slot: the "invalid link" answer, which anyone can trigger at will, is dropped when the chat is not ready, and a confirmation waits at most three per-chat intervals.

The sender's `running` flag in memory can briefly disagree with `sender_state` after a halt or a resume; candidates and claims both require the stored `sender_state = 'running'`, so the database decides, and the membership side follows the flag for at most one probe period (60 s).

The alert text is plain text: asset, venues, view, net profit, return, data and calculation times, "valid until HH:MM:SS UTC", a link `WEB_BASE_URL/#/signals/<episode>` and `ref D<delivery_id>`.

### Token, sender state and rights

- The token is read once from `TELEGRAM_BOT_TOKEN_FILE`; `TELEGRAM_BOT_TOKEN` is refused at start. Without a file the sender is `disabled` and nothing is sent; the consumer and the sweep still run, so deliveries end honestly.
- `TELEGRAM_API_URL` defaults to `https://api.telegram.org`. An override needs `TELEGRAM_ALLOW_INSECURE_API_URL=1` and a loopback IP literal (`127.0.0.1`, `[::1]`; not `localhost`, which would trust name resolution), because every request path carries the token.
- Redaction: the HTTP client replaces the token in every transport error and refuses redirects; the errors handler logs only the error class and an update ID; `last_error` columns hold the error class and Telegram's description with URLs and `arbt_` tokens removed, at most 200 characters; log attributes never carry URLs, bodies, update texts or binding tokens. `WithDebug` is never used (a test scans the module).
- `getMe` runs at the start of every term, every minute (every 30 s while the sender does not run) and whenever the admin changes the channel. A rejected token halts the sender (`sender_state = 'halted'`, audited as `telegram.sender.halted`); a later success resumes it (`telegram.sender.resumed`) without a restart. While halted, rows stay `pending` and expire normally; the reconciler and the update handlers wait.
- The rights check runs after each successful `getMe`: the configured chat must be a channel without a public username, and the bot an administrator that can post messages, invite users and restrict members. The result and its reason are stored in `telegram_settings`, shown to the admin, and on `/status`.
- **Rights belong to the channel they were checked in.** After a channel change `rights_ok` still describes the old channel until the next check, normally within a second. The channel claim, the join approval, link issuance and the retry of failed removals therefore also require `rights_checked_at >= updated_at`; a missing check fails that too. The sweep does not, so channel deliveries wait for the check instead of being revoked. PostgreSQL's clock sets both times, so a skewed notifier clock cannot make an old check look fresh.

### Membership state machine

| From | Event | To |
| --- | --- | --- |
| (insert by the API) | the user asks to join | `link_requested` |
| `link_requested` | the reconciler created the 24-hour join-request link (active binding, `channel` grant, rights) | `link_issued` |
| `link_requested` | no link within 24 hours | `removing` |
| `link_issued` | the approval returned `ok`; or it failed in any way (a lost response, "already a participant") and `getChatMember` shows the account; or a `chat_member` join of that account was confirmed by `getChatMember` | `member` |
| `link_issued` | the link expired: `getChatMember` shows the account present (an approval whose response and member update were both lost) | `member` (or `removing` without the grant) |
| `link_issued` | the link expired and `getChatMember` shows the account absent | `removing`; a failed check is retried after 5 s, never assumed |
| `link_requested`, `link_issued`, `member` | the bound account differs, the binding is absent or revoked, the `channel` grant is gone, or the user is disabled | `removing` |
| `removing`, `revoke_failed` | the link revoked, `banChatMember`, `unbanChatMember{only_if_banned}`, and `getChatMember` shows the account gone | `removed` (audited as `channel.member.remove`) |
| `removing`, `revoke_failed` | missing rights, 403 or another Telegram error | `revoke_failed` with the sanitized reason; retried only while `rights_ok`, after 5 s doubling to 5 min per failure (kept by the leader, restarted with each term) |

- A `blocked` binding (the user blocked the bot) is not a removal trigger: the identity is still proven, and a pending join request of that account is still approved. A new link is issued only for an `active` binding, as D4/C1 specifies (the user asks in the web with an active binding); a user who blocked the bot unblocks it with `/start` first.
- Locking: one mutex serializes the Telegram steps of the update handlers and the reconciler, so approvals and removals never interleave their calls. Database transitions are not under that mutex (`MarkMembershipsRemoving` runs outside it); they stay safe because every membership `UPDATE` is conditional on the row's current state. Keep those predicates.
- An account that joins without an open membership row is untracked: it is removed (ban, then unban) and audited as `channel.member.untracked_removed`. A join is a change from outside the chat (left or kicked) to member or restricted; other changes, such as an admin demoting a co-admin or lifting a restriction, are ignored, as are administrators and the creator. An account whose link was issued is tracked even before its approval was confirmed: a lost approval response is settled by `getChatMember` on the join, never by a ban.
- **Untracked-member caveat.** Members who joined before the notifier managed the channel and never change status cannot be listed through the Bot API. Start with a fresh private channel, or remove the existing members once.
- **Bound.** A committed revocation reaches Telegram within 10 s per user while the bot keeps its rights (the reconciler runs every second). Bulk removals are subject to Telegram's rate limits; failures stay visible as `revoke_failed`.

### Revocation propagation

| Cause | Personal alerts | Channel |
| --- | --- | --- |
| `bot` grant removed or user disabled | the cache stops inserting within 2 s; claim and sweep revoke the rest before any call | user disabled: membership removed |
| binding unlinked by the user or an admin | `revoked` | membership removed |
| binding replaced by another account | the new chat from then on | the old account removed before the new one may join |
| the user blocked the bot (403) | `failed`, binding `blocked`; a new `/start` reactivates it | unchanged |
| `channel` grant removed | — | `removed` within 10 s; `revoke_failed` visible to the admin |
| the bot lost its rights, or the channel became public | channel deliveries `revoked` while `rights_ok = false` | `revoke_failed` until fixed, then completed |
| the token was revoked (401) | the sender halts, rows stay `pending` and expire; resumes after a successful probe | the reconciler waits and resumes the same way |

### Residual risks

- **A leaked deep link.** Anyone who obtains an unused binding link can redeem it within its 10 minutes. Issuance needs a web session, the token is single-use, the bot confirms the platform username, the web shows the bound account, and every binding is audited.
- **Lost updates.** Telegram keeps updates for 24 hours; a longer outage loses join requests and `/start` messages (the user requests a new link). Also lost: an update whose handler fails on a database error, and the update in flight when the term ends (the library has already confirmed its offset). A lost join request stays pending in Telegram: the user cancels it there and asks again, or it ends with the link's 24-hour expiry. A lost member update after an approval is no longer harmful: the approval itself and the expired-link check confirm membership through `getChatMember`.
- **Channel change.** Closed by a guard in the API; see "Channel change" in part 3.
- **`unknown` may hide one missed alert**; by design it never causes a duplicate.

### Deviations from the plan in part 2

| Plan | Implemented | Reason |
| --- | --- | --- |
| `internal/notify/updates.go` and `channel.go` as separate components | one `membership` type: update handlers in `updates.go`, rights check and reconciler in `channel.go` | Both change the same membership rows and share one lock, so join approvals and removals never interleave on the leader. |
| The sender marks exhausted retries `failed` | the sweep does (`retry_wait` with 5 attempts, once due) | One place classifies every due row that can no longer be sent. |
| `TELEGRAM_*` read in `cmd/notifier` | read by `notify.LoadConfig`, which `cmd/notifier` calls | The existing configuration path of the process. |
| Reconciler every 2 s | every 1 s | Keeps the 10 s per-user bound with room for one failed attempt. |
| Telegram tests as unit tests with a fake clock | PostgreSQL-backed tests with a fake clock (they run in `make qa-lifecycle`), plus pure unit tests for the limiters and the outcome classifier | The claim, the sweep and the fences are SQL; the times they compare are passed from the injected clock, so the tests are deterministic. Only the freshness of the rights check compares two times of PostgreSQL's clock. |
| `/start` replies only on success or refusal | also "invalid, expired or already used" for a token that does not bind, within the per-chat limit and dropped when the chat is not ready | The user otherwise gets no answer; the limit keeps it from being an amplifier. |
| Removal triggers include an expired issued link | an expired link is first checked with `getChatMember` | A member whose approval response and member update were both lost is confirmed, not banned (pre-mortem 15). |

## Part 3: the notify API (PR C2, task #41)

`internal/notify/notifyapi` serves the binding, channel, rule and delivery endpoints in the `api` process as `arb_api`, with only the rights listed in `db/privileges.md`. The API never reads the bot token and never calls Telegram: it writes requests to the database and the notifier acts on them. The endpoints are listed in `docs/contracts/v1/README.md`, "Notify endpoints".

### Decisions

- **Grants are checked at the request, effects by the notifier.** A handler checks the grant on the request's principal and does not re-check it under a lock: the notifier re-checks grant, user and binding before every effect, so a grant removed in between produces no alert and no link. Listing and deleting rules and unlinking need no grant, so a user who lost it can still clean up.
- **Scope in every query.** Each query on one rule matches its target and owner (`bot` and the caller, or `channel` and no owner), so a foreign or shared rule is the same 404 as a missing one.
- **The cap of 20 rules** holds under concurrent creations: the user's row is locked first, then the rules are counted in a statement of their own.
- **Binding tokens** (`arbt_…`) leave the process only in the `POST` response. The database holds the SHA-256; the audit row records the user and the expiry. Without `TELEGRAM_BOT_USERNAME` issuance answers 503; a malformed value stops the process at start. The name must be the bot whose token the notifier holds; the API cannot check it.
- **Unlinking** ends the binding and the user's unused links, and is 404 only when there was neither, so a leaked link can be ended before any account is linked. An admin can do the same for any user (`DELETE /v1/admin/users/{id}/telegram`): a disabled user cannot sign in to unlink, and an account stays reserved for its user until it is unlinked. The audit row names the admin as the actor and the user as the target.
- **A join needs confirmed rights.** A new request is refused with 409, not queued, unless the bot's rights are confirmed in the current channel. Otherwise a join to a mistyped channel would open a membership that can never be removed and that blocks the correction. A user with an open request still gets it back with 200, since nothing new is created.
- **The `settings` scope of an API key** covers rules and deliveries, reads included. Two consequences: a key issued with `settings` in stage 9 gains rule management when this is deployed, and a key with only `settings` can read signal data through delivery payloads without the `read` scope.
- **Audit** rows are written in the transaction of the change: `rule.*`, `rule.shared.*`, `telegram.bind_token`, `telegram.unbind`, `channel.set`, `channel.join_request`.
- **Housekeeping.** Hourly on each replica, separately from the access purge: binding tokens a day after they expired or were consumed, and rules 30 days after their deletion, once no delivery refers to them. Rules a delivery insert holds at that moment are skipped, and one failing purge does not stop the others.
- **The per-user delivery list has no index of its own.** The query goes through the user's rules, one at a time, over the unique key on `(rule_id, …)`, so it reads only that user's rows. On a log of 205,000 deliveries from five other users a page read 0, 20 and 5,000 rows for users with 0, 20 and 5,000 deliveries, in about 10, 10 and 20 ms; most of the first two is JIT compilation, and the first such query of a connection took about 0.4 s. The cost grows with the user's own deliveries of the last 30 days. `notify_rules_owner` is partial (`deleted_at IS NULL`) and deleted rules keep their deliveries listed, so the query also scans `notify_rules` for the user's rules. Both delivery lists run on the log pool they share with the signal history, so a slow page cannot hold a connection the credential checks need. An index on `(user_id, delivery_id DESC)` makes a page constant and avoids the rule scan; it is planned for the next migration. `TestOwnDeliveriesPlan` guards the plan until then.

### Channel change

`channel_memberships` has no channel column, so every membership refers to the configured channel. Changing it with members in place would leave them in the old channel, count them as tracked in the new one, and aim their later removals at the wrong chat. `PUT /v1/admin/telegram/channel` therefore refuses with 409 to set a different channel, or to clear it, while any membership is not `removed`, also when the channel is currently unset. The same channel again is a no-op that leaves `updated_at` alone. The guard locks the `telegram_settings` row `FOR UPDATE` and a join takes it `FOR SHARE` before inserting its membership, so a join either commits first and blocks the change, or sees the new channel and is refused until the bot's rights there are confirmed.

Procedure for the admin:

1. Remove the `channel` grant of every member.
2. Wait until `GET /v1/admin/telegram/members` shows only `removed`.
3. Change the channel, check `rights_ok`, then grant `channel` again; the users ask for new links.

**Stuck removals.** When the old channel was deleted or the bot lost its rights there, removals cannot complete: the rows stay `revoke_failed` and the change stays blocked. This is deliberate, because the notifier cannot prove that those accounts left. Give the bot its rights back if the channel still exists. If it does not, an operator with database access confirms that nobody can still read the old channel and marks the rows `removed`; no endpoint does this. Channel-scoped memberships (a `channel_chat_id` column, removals on the row's own channel) would lift the restriction. They are a possible follow-up and not implemented.

### Deviations from the plan in part 3

| Plan | Implemented | Reason |
| --- | --- | --- |
| The purges are added to `access.Service.Housekeep` | `notifyapi.API.Housekeep`, called next to it by the API process | `access` does not depend on the notify package. |
| — | A single-venue filter is refused | A route has two venues and both must be listed, so such a rule could never match. |

## Measured delivery faults (task #43)

`cmd/channels-verify` runs after the browser part of `make qa-channels` on the same stack, with the Telegram double. It creates its accounts in the access service and does everything else as a user or admin does, over HTTP. The scenario numbers are those of the stage 10 plan. Synthetic feeds, one notifier except in 13; the full local run of 2026-12-23:

| Scenario | Expected | Observed |
| --- | --- | --- |
| 6 fee parity | a rule between the two profits fires for `fee-low` only; a rule below both fires once per view; every message equals the API's signal at its revision | profits 3.9417 and 3.4233, threshold 3.6713: 3 alerts, none from `fee-high` |
| 6 replay | a durable recreated before the arming events alerts nobody, `replay_guarded` grows | 353 events replayed: `replay_guarded` 6, no new delivery; a new rule then alerted |
| 7 429 twice, `retry_after` 3 | sent after both waits, one message | one message, 6.5 s after the first attempt |
| 8 lost response | `unknown`, no retry within 60 s | 1 call and 1 message in 62 s; the episode stayed open and 8 other alerts of it reached the same chat, the last after the 60 s |
| 9 expired before send | `expired`, no message | 1 refused call, no message; the next episode alerted in the same chat |
| 10 bot rights | no channel alert without the post right or in a public channel, the reason on the admin's page; a removal refused with "not enough rights" shows `revoke_failed` and completes after the right returns | both alerts `revoked` without a call, the third sent; removed 6.1 s after the right returned, on the second ban, then confirmed by `getChatMember` |
| 11 channel access | only the bound account joins; an untracked one is removed and audited; a replaced account is out before the new one joins; a blocked bot changes nothing; `removed` within 10 s of the grant | as expected; removed after 0.9 s, with the link revoked |
| 12 `bot` grant removed | the waiting alert becomes `revoked`, no call and no new alert | 0 calls after the removal; a second user with the same rule got both alerts |
| 13a lock session terminated | the standby leads within 3 s, its consumer advances within 20 s | 0.1 s, 0.3 s; 2.0 s for both in a partial run, because the standby retries every 2 s |
| 13b leader frozen (`SIGSTOP`) during a send | the standby leads within 8 s, its consumer advances within 20 s; resumed, the old leader sends nothing | 6.4 s, 12.0 s; 0 sends by the resumed process while 7 alerts were due; the interrupted alert is `unknown` with one message |
| 14 token rejected | halted and shown to the admin, no `unknown`; resumes within 60 s without a restart | 3 alerts stayed `pending` and were sent; resumed after 30.1 s in the same term |
| 15 examples | `rest.sh` prints every section; `wsclient` prints a snapshot, consecutive changes, a new snapshot after a view change, and 4401 within 5 s of the key's revocation | as expected; closed after 0.2 s |
| 17 live Telegram | rights, one alert and a removal in a test channel | live run of 2026-12-23, scenario 17 alone: rights and privacy confirmed, one alert sent (187 ms), the test account removed and not left banned; the guided run of the same day passed every step (results below). Without the switch: `external_telegram: unverified` |

In 13 the 18 alerts of both parts produced 18 messages, none twice for a delivery or a dedup key.

Final states of the 44 alerts of that run: 37 `sent`, 2 `unknown`, 1 `expired`, 3 `revoked` and 1 `failed`, the alert to the user who blocked the bot in 11; the double holds exactly one message for each `sent` or `unknown` alert and none for the others. `latency_ms` of the 37 sent alerts: p50 15 ms, p95 331 ms, at most 345 ms. It is the age of the content when Telegram accepted it, not how long the alert waited: a waiting alert takes over the values and the calculation time of each new revision, so alerts held back for 30 s count with their last revision. The double answers at once on the same host, so the numbers exclude Telegram and the network.

- **Halted probe.** Scenario 14 found that a token that worked again just after a rejected probe resumed sending after 61.1 s: the minute until the next probe, plus the poll and the dispatch. The probe period is therefore 30 s while the sender does not run.
- **Handover.** After a clean stop the next leader could wait the whole `CONSUMER_ACK_WAIT` (12 s) for its first event: the consumer loop, which the engine shares, discarded a message that was delivered but not yet read. It now drains and hands such a message back.
- **Events too late to send.** While catching up, the notifier armed a rule with an event that had 163 ms of validity left. A send requires up to 1 s, so the alert expired at once, and the armed rule stayed silent for the rest of the episode. Such events are now skipped like expired ones and count in `expired_skipped`; the next revision arms the rule.
- **Stalled consumer.** nats.go 1.56 (the latest version) can skip a pull request when messages are pulled one at a time. Under load this stopped the projection for 30 s, and then the engine ended with `no heartbeat received`. The loop now checks the request behind a message that takes longer than 100 ms, which sends a skipped one. A client goroutine held up for longer than that at this point still stalls the consumer, with the same error after 30 s. An outage does not end the consumer; a server that is silent on a live connection does, after 30 s. Larger pull requests would hide the race, but a frozen leader would then keep receiving messages.
- **`max_age_ms` 60000 for scenario 6 only.** The replay must find its events unexpired, or they are skipped before the guard. The other scenarios and the browser part need the 5000 of the QA topology, so the verifier restarts the engine on a copy with the longer age for this one scenario.
- **The replay starts before the rules' first events.** `last_revision` moves only when a rule's state changes, so the guard stops the events up to the arming one. A rewind by a fixed number of messages could miss it and prove nothing.
- **Scenario 9 stops the engine, not a venue.** Without a venue the engine withdraws the signal, and the withdrawal makes the alert `superseded`.
- **Who sent it.** The double sees one bot, whichever process calls it. In 13 the second notifier therefore reaches the double through a proxy that counts its sends.
- **The leak scan has no exclusions.** The plan excepts the double's request records and the inputs with `/start` texts; neither is written to a file, so nothing is left out. Join-request links are not in the scanned set, as in the plan: the database log holds them, and the notifier approves only the bound account.

## Local verification

`cmd/telegram-fake -listen 127.0.0.1:18081` serves the fake. Point the notifier at it with `TELEGRAM_API_URL=http://127.0.0.1:18081` and `TELEGRAM_ALLOW_INSECURE_API_URL=1`. Its control endpoints (documented in `internal/notify/telegramtest`) queue faults and updates, set a chat's privacy, the bot's rights and member statuses, and list the recorded calls. The recorded calls contain message texts and are a declared exception of the leak scan.

`CHANNELS_ONLY=10,13 make qa-channels` runs only those delivery fault scenarios, without the browser part; the run, in its last line, and its report are marked partial and are no acceptance. An unknown number fails the run, and `CHANNELS_ONLY` is refused when `CI` is set.

**Live Telegram** (scenario 17, optional). Use a bot and a private channel made only for this test, with no other people in the channel: the notifier removes whoever joins it during the run. `TELEGRAM_TEST_ACCOUNT_ID` must be the test account, because the run removes that account from the channel; a mistyped ID of another member would remove that person. The recommended run is scenario 17 alone, where no synthetic account was ever linked.

1. Create the bot with BotFather and save its token, and nothing else, in a file outside the repository with mode 600.
2. Create the private channel and make the bot its administrator with the rights to post, to add subscribers and to ban users. If Telegram shows no switch for the last one, leave it: the run names a missing right before it sends anything.
3. Let the test account join by an ordinary invite link and send `/start` to the bot. Post any message in the channel.
4. Read both numeric IDs. The token must not get into a browser, the shell history or the process list, so it is read from the file; do this before the run, which drops these updates:

   ```bash
   curl -sS --config <(printf 'url = "https://api.telegram.org/bot%s/getUpdates"\n' "$(< /absolute/path/token)") \
     -d 'allowed_updates=["message","channel_post"]' |
     jq -c '.result[] | {channel: .channel_post.chat.id, account: .message.from.id}'
   ```

5. Run from the root of the repository:

```
QA_TELEGRAM_LIVE=1 TELEGRAM_TEST_BOT_TOKEN_FILE=/absolute/path/token \
TELEGRAM_TEST_CHANNEL_ID=-100... TELEGRAM_TEST_ACCOUNT_ID=... \
CHANNELS_ONLY=17 make qa-channels
```

Success is the line `PASS 17: live Telegram: external_telegram: rights and privacy confirmed, D<n> sent; the test account was removed` and exit code 0. The last line, `PARTIAL RUN, no acceptance`, is normal here: it refers to the other scenarios. The account ID is optional; the account must join again before the next run. No other program may poll the bot meanwhile. Without `CHANNELS_ONLY` the leg runs after all other scenarios; a selection without 17 is refused while the switch is on.

The harness unlinks every synthetic account, so that none of their IDs reaches Telegram, and drops the updates Telegram has queued for the bot since its last poll: a join from before the run would otherwise get that person removed. If that fails, the live notifier is not started. Updates that arrive after the drop are handled as usual. The notifier then checks the channel, sends one alert and removes the account. This leg proves neither linking an account nor joining through the bot, and it creates no invite link; the guided run below does.

A removal is a ban followed by an unban. After a failed or interrupted run, look at the channel's list of removed users and unban the test account there if it is listed; until then it cannot join again.

The token is in the leak scan; the channel and account IDs stay in the database log of the evidence, so do not share that. Without the switch the run reports `external_telegram: unverified`.

**Guided live run.** `QA_TELEGRAM_LIVE=guided` with the same settings continues scenario 17 with a person who has the channel's owner account and the test account ("the second account") on a phone. The account ID is required. The second account may start in or out of the channel; anyone beyond the owner, the bot and that account stops the run before it changes anything. Telegram's count includes the bot (seen live, not documented): 2 for the owner and the bot. Revoke old invite links first, because the bot removes whoever joins. `QA_TELEGRAM_PUBLIC=1` adds the last two steps; the bot looks at the channel once a minute, so `DONE` can take over a minute there.

```
QA_TELEGRAM_LIVE=guided TELEGRAM_TEST_BOT_TOKEN_FILE=/absolute/path/token \
TELEGRAM_TEST_CHANNEL_ID=-100... TELEGRAM_TEST_ACCOUNT_ID=... \
CHANNELS_ONLY=17 make qa-channels
```

For each step the run prints `WAIT <n>: <what>` and writes the full instruction, with its link, to a private file whose path it prints once. The file is replaced at every step and deleted at the end. The run sees by itself when a step is done (`DONE <n>`). It waits 30 minutes for a step; a step with a binding link gets a new link every 10 minutes, three in all. The first failure ends the run. What has to be put back in Telegram then follows `RESTORE IN TELEGRAM`, as the last lines of the output and in `restore.txt` of the evidence.

| Step of the person | What it proves |
| --- | --- |
| the second account presses Start in the binding link | the binding belongs to that account, and an alert reaches it |
| (none) | the leader is frozen with alerts due and resumed: the bounds of scenario 13b, no alert twice, no send by the resumed process |
| the second account blocks the bot | the next alert is `failed`, the binding `blocked` |
| the second account unblocks the bot and presses Start in a new link | the new leader handles updates: the binding is active again, an alert is sent |
| the second account enters without the bot, by an ordinary link or added by the owner | an untracked member is removed and audited |
| the second account asks to join through the bot's link | the bot itself approves the request; `getChatMember` confirms the member |
| the owner switches the post right off | the admin sees the reason, a channel alert is `revoked` without a call |
| the owner switches the post right on | the rights are confirmed, a channel alert is sent |
| the owner switches the ban right off | without the grant the removal is `revoke_failed` with the reason |
| the owner switches the ban right on | the bot removes the account: `removed`, confirmed, not banned, the link revoked |
| optional: the owner makes the channel public, then private | "public channel", the alert `revoked` without a call; then confirmed rights |

- **The evidence is private.** The links stay out of the output. The database log in `stack.log` holds the join link, the channel ID and title, and the ID and username of the second account. Do not share it.
- **Two pollers.** Telegram answers the older of two `getUpdates` calls with 409. The notifier logs `class=conflict` and polls again after 0.1 s, doubling to 5 s; the term goes on, and an unconfirmed update is delivered again. The run reports the number of such lines.
- **The ban right.** Change rights on a phone or in the desktop app: the web version shows no "Ban Users" and switches it off when it saves. Older apps show no switch for it either. The instruction then has the owner remove the bot from the administrators, which makes the removal fail as well.
- **The notifiers call Telegram through a proxy of the run on the loopback address**, which tells whose send it was. It closes idle connections after 10 s, as the notifier does. A connection error reaches the notifier as a 502, so a send is recorded as `unknown` even when nothing was sent. The short leg before it connects directly.
- **Not possible live:** 429, a lost response, a rejected token and a join link used by a wrong account, which needs a third account. The double proves them (7, 8, 14 and 11).

Result of 2026-12-23 at revision 91eaafb, with the public steps, scenario 17 alone: every step passed.

| Check | Measured on Telegram |
| --- | --- |
| members before the start | count 2: the owner and the bot |
| binding | active for the right account; its alert was sent |
| leader frozen and resumed | the standby led after 6.57 s, its consumer advanced after 12.15 s; 8 alerts due: 4 sent, 1 `unknown`, 3 `expired`; none twice, no send by the resumed process |
| two pollers | one 409, at the resumption; the later steps show that updates still arrived |
| bot blocked, then unblocked | the alert `failed`, the binding `blocked`; after a new link active again, the alert sent |
| entry without the bot | removed as an untracked member and audited |
| join request | approved by the bot, confirmed by `getChatMember` |
| no post right (the ban right was off as well, see below) | the admin saw the reason, the channel alert was `revoked` without a call; with the right back an alert was sent |
| no ban right | `revoke_failed`; Telegram answers "Bad Request: not enough rights to restrict/unrestrict chat member". Removed within 1 s after the run saw the right again, not left banned, the link revoked |
| public channel | "public channel", the alert `revoked` without a call; private again: rights confirmed |
| age of the content when sent, 11 alerts | p50 165 ms, p95 and maximum 3,987 ms |

The maximum is the first alert after the failover. Its content was calculated while no leader consumed, 3.8 s before the new leader stored the alert; the send itself took 129 ms. The sends of all 11 alerts took 128 to 186 ms.

Three steps went another way than the instruction then said, and it now covers this:

- **Binding.** The link did nothing in a chat that was already open, so the person sent `/start <token>` as a text message. Opening the link and pressing Start was not proven.
- **Entry without the bot.** The ordinary link did not work: the app remembered the channel the account had been removed from. The owner added the account through "Add Subscribers" instead. The notifier gets a `chat_member` update for this too, but joining by an ordinary link was not proven.
- **No post right.** The rights were changed in the web version, which switched the ban right off too. The admin sees one reason for all three rights, so a missing post right alone was not proven live; the double proves it (10).

Three earlier attempts did not finish: in two a wait for the person ran out, in the binding and in the entry without the bot. In the third the call that counts the members failed at the start; the same call worked later, and the run now repeats it: no new try starts after 15 s.

`QA_TELEGRAM_LIVE=rehearsal CHANNELS_ONLY=17 make qa-channels` runs the same steps on the double and proves nothing about Telegram. It takes the stand's synthetic token and refuses the settings of a real bot. `qa/channels/person.py` plays the person. `QA_TELEGRAM_PERSON` selects how: `willing` (the default) and `no-ban-switch` pass; `wrong-account`, `manual-approval` and `stop` must fail. No default or CI run uses it.

## Rollback

1. Remove the channel members the notifier added while their identities are still known: the admin removes them, or a follow-up `notifierctl` does. Otherwise Telegram membership outlives the database state.
2. Stop the notifier.
3. `nats consumer rm SIGNALS notifier`, with the [tool of the runbooks](../operations/runbooks.md#commands-for-nats).
4. `goose down-to 6`: 00009 returns the API to `arb_app`, and 00007 revokes every grant it made.
5. As the database operator: `DROP OWNED BY arb_notifier; DROP ROLE arb_notifier`.
6. Deploy the previous release; its notifier is the health-only stub.
7. Topology files with `fee_source` and `reviewed_on` roll back together with the binaries.
