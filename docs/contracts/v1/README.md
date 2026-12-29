# ArbAnalytics data contracts v1

The REST API returns pre-funded spot estimates for the caller's authorized view. The same signal payload travels through NATS and WebSocket. Synthetic and live observations carry distinct `mode` values. Stage 1 uses the synthetic catalog, two simulated venues and locally authored levels. [Market admission](../../market-admission.md)

## Wire formats

All frames are UTF-8 JSON objects. Read the `type` discriminator before decoding the payload. REST operations, parameters, responses and credential schemes are in the [OpenAPI document](openapi.yaml). The [event union](events.schema.json) references the [normalized book](book.schema.json), [active signal](signal.schema.json) and [shared primitives](common.schema.json).

| Wire type | Delivery | Meaning |
| --- | --- | --- |
| `book.state.v1` | NATS Core, `book.state.v1.<partition>` | Complete two-sided book or an invalidation with empty sides and a reason. Replace the previous state for the venue/instrument. |
| `signal.upsert.v1` | JetStream, `signal.upsert.v1.<partition>` | The full active signal creates the episode at revision 1 and replaces it at later revisions. |
| `signal.withdraw.v1` | JetStream, `signal.withdraw.v1.<partition>` | Terminal revision with episode ID, reason, withdrawal time and the last active expiry. |
| `signal.epoch.v1` | JetStream, `signal.epoch.v1.<partition>`; internal, never sent to clients | Ownership-epoch marker of a partition ([internal schema](internal.schema.json)). See [Ownership epochs](#ownership-epochs-and-the-consumer-fence). |
| `engine.refresh.v1` | NATS Core broadcast; internal | Asks every engine to re-assert its markers and republish its active signals. The payload is the empty JSON object `{}`; receivers ignore it. |
| `stream.snapshot.v1` | `GET /v1/signals` or initial WebSocket frame | Complete active set, projection epoch and view cursor. An empty array clears the view. |
| `stream.change.v1` | WebSocket `/v1/stream` | One committed signal mutation with the next cursor in this authorized view. |

`<partition>` is one deployment-assigned NATS token. Books have one active writer per venue/instrument. Signal mutations share a partition for a canonical base asset. Raw exchange deltas are adapter inputs. A Core subscriber can start with any ready full state. Upon reconnect or suspected loss it invalidates cached state and waits for the producer to re-announce a complete snapshot. Producers periodically re-announce the current state with its original market timestamps on a quiet market. A duplicate cannot renew freshness.

The WebSocket upgrade accepts the same credentials and preset/size query parameters as the REST snapshot. The server checks permission on connection and enforces revocation on active subscriptions. Credentials travel only in the `Authorization: Bearer` header or the session cookie, never in the query string; a cross-origin upgrade is refused. A request made after a revocation commits (key, session, grant or account) is refused on every API replica. An open stream whose access ended closes within **5 s** with close code `4401` (`access revoked`); one whose access cannot be re-checked closes with `1011` (`access unverifiable`). If the revocation interrupts a frame being written, the connection ends without a close frame (`1006`); the client treats it like any disconnect. A client reconnects with a valid credential and starts again from a snapshot; after `1011`, `1006`, a `429` or a `503` it waits with jittered exponential backoff, added to the `Retry-After` of the answer, so a database failover does not turn into a synchronized reconnect storm. A storage failure during a credential check answers `503` with `Retry-After`, never `401`. The access model is in [docs/decisions/access.md](../../decisions/access.md), the limits are [below](#limits). A change of filters, authorization, or selected preset starts a new snapshot. A projection atomically commits its state and cursor before it announces a change. The server buffers changes while acquiring a consistent snapshot, drops buffered cursors at or below the snapshot and sends subsequent changes in order. If an active signal leaves the filtered view without a global withdrawal, send a replacement snapshot for the view.

Epochs are opaque generation IDs: book connection, calculation owner and authorized projection have separate scopes. Clients compare a cursor only within its projection epoch and identical view. Process the next integer cursor, ignore repeated/older cursors and replace the view from a full snapshot on a skipped cursor, epoch change, reconnect or buffer overflow. Periodic cursor reconciliation uses the current REST snapshot, so loss of the last notification also converges. Durable consumers deduplicate by `(episode_id, revision)`. Withdrawals are terminal. A recurrence starts a new episode at revision 1. A revoked writer cannot issue changes in a new epoch. The signal's inclusive expiry bounds local visibility during silence or a delivery outage.

## Limits

Each API replica counts on its own, so the numbers are what one replica allows.

| What | Limit | Answer |
| --- | --- | --- |
| Requests of one user | 100 at once, then 10 per second. Web sessions and platform keys count apart, all keys of a user together | `429` with `Retry-After` |
| Open streams of one account | 5 | `429` with `Retry-After` |
| Open streams of all users | 200 | `503` with `Retry-After` |

- Every request with a valid session or key counts, the opening of a stream too. The frames of a stream do not count. For live signals open a stream instead of polling `GET /v1/signals`.
- Never refused by the limit of requests: `GET /v1/clock`, `GET /v1/me`, `GET /v1/keys`, `GET /v1/telegram/binding`, `GET /v1/admin/users`, `GET /v1/admin/invitations`, and what takes access away: logout, revoking a key or an invitation, removing a grant, disabling a user and unlinking a Telegram account.
- Some operations have a lower limit of their own as well: login, registration, new keys, and [changes of rules and links](#notify-endpoints).
- `Retry-After` is in seconds. A client that waits at least that long, plus a random time, does not meet the others that were refused at the same moment.
- The numbers may change with the deployment's capacity. Rely on the answers, not on the numbers.

## Ownership epochs and the consumer fence

Since stage 8 the `epoch` of a signal mutation is the partition's ownership epoch: a canonical decimal string matching `^[1-9][0-9]{0,14}$`, issued by the ownership store and only increasing. Clients treat it as opaque, as before. Any other value, including the 16-character hex epochs of earlier releases, reads as epoch 0. The owner of a partition publishes `signal.epoch.v1` (`partition`, `epoch`, `at_ms`) before its first mutation, and again on every refresh.

Every lifecycle consumer (history, the projection and the notifier) applies one rule per partition, in stream order:

| Message | Condition | Effect |
| --- | --- | --- |
| marker | no stored epoch, or `epoch` ≥ stored | store `epoch`; withdraw every open episode of the partition opened under an older epoch whose `expires_at_ms` ≥ `at_ms` |
| marker | `epoch` < stored | drop |
| mutation | stored epoch exists and equals `epoch` | apply |
| mutation | anything else | drop (counted as epoch-fenced) |

A raise withdraws each older episode at `at_ms` with reason `market_unavailable`, the consumer's next revision and the marker's `epoch`, so clients see an ordinary `signal.withdraw.v1`. Episodes that already expired stay expired. A consumer that lost its stored epoch (a projection restart) drops mutations until the owner re-asserts its marker. A consumer that sees a stream gap, or drops a mutation above its stored epoch, broadcasts `engine.refresh.v1`; the owners then confirm ownership, re-assert their markers and republish. Upgrades are all-at-once: a stage 8 consumer drops every mutation of an older engine (epoch 0), so engines and consumers are upgraded together.

## Reads: presets, markets, history and clock

`GET /v1/presets` lists every preset of the deployment's topology with its budget sizes (`quote_budgets`), the one quote asset all markets share, the fee schedule's `fee_source` and its `reviewed_on` date. `GET /v1/markets` lists each asset's market per venue; `mode` is the deployment's mode, and `admitted` is true only in a live deployment, which serves admitted markets only. Both need a session or a key with the read scope.

`GET /v1/history` returns stored revisions and withdrawals, newest first by recorded time (ties by episode ID, then revision, both descending), at most `limit` (1 to 100, default 50) per page. The optional filters `preset_version`, `requested_quote`, `asset_id`, `from_ms` and `to_ms` (inclusive Unix milliseconds of the recorded time) narrow it; the saved view does not apply. `next` is an opaque base64url token for the following page, passed back as `after`, or `null` on the last page. A token is checked strictly: an edited, truncated or re-encoded token is refused with `400`. Paging never returns a change twice. History is not a tail: changes committed while you page normally appear only on a new first page, and a change committed concurrently with a page may appear on a later page of the same pass or be missed by it. Follow live changes on the WebSocket stream. History is retained for 7 days by default.

`GET /v1/clock` is public and returns the server time `{now_ms}`, the clock that decides signal expiry. `GET /v1/admin/invitations` lists invitations for admins without their tokens: role, grants, creation and expiry times and a status of `active`, `consumed`, `revoked` or `expired`.

Integration examples (curl and a Go WebSocket client) are in [docs/api](../../api/README.md).

## Notifier

The notifier is a fenced lifecycle consumer on its own durable, `notifier`, with the rule above applied in the same PostgreSQL transaction as its effects; a gap or a dropped higher-epoch mutation broadcasts `engine.refresh.v1` like any other consumer. One process leads at a time (a PostgreSQL session advisory lock); a standby takes over within about 7 s of a frozen or lost leader, and its consumer advances within `CONSUMER_ACK_WAIT` + 8 s (20 s at the 12 s default, which must stay at most 15 s). The durable is created only when it is missing, never updated; a durable whose ack policy, ack wait, pending limit or subjects differ is refused until an operator removes it. The design and its deviations from the stage plan are in [docs/decisions/notifier.md](../../decisions/notifier.md).

An alert rule watches one view (`preset_version`, canonical `requested_quote`) and compares the engine's own `net_profit_quote` or `return_on_purchase_cost_pct` with its threshold; nothing is recalculated. State is kept per rule and episode. An upsert at or above the threshold arms the rule and creates one delivery, unique per `(rule, rule version, episode, arming revision)`; the rule re-arms when the value falls below `rearm_below` (default: the threshold). A crossing is suppressed, and consumed, when a delivery of the same rule and route (asset, buy venue, sell venue) was attempted less than `min_interval_s` ago. An event at or below the episode's last state-changing revision is a replay and changes nothing, whatever rule version wrote that state, so a recreated stream or rewound durable never alerts twice nor reopens a withdrawn episode; a rule edit only restarts the threshold evaluation. Upserts that have expired, or have less validity left than a send requires (a quarter of `max_age_ms`, at most 1 s), are skipped. A withdrawal or an epoch close ends the episode for every rule and supersedes its unsent deliveries; a later upsert of an armed episode refreshes the unsent delivery's content and validity.

Deliveries are a PostgreSQL outbox and the delivery log: `pending` or `retry_wait` until sent, then `sending` and one of `sent`, `unknown`, `failed`, `expired`, or, without an attempt, `superseded` (rule edited, disabled or deleted; episode ended), `revoked` (grant, user, binding or channel), `suppressed` or `expired`. A delivery is `sent` only with Telegram's message ID; an ambiguous send is `unknown` and never resent. Exactly-once delivery is not promised.

### Notify endpoints

| Endpoint | Credential | Notes |
| --- | --- | --- |
| `GET/POST/DELETE /v1/telegram/binding` | web session | `POST` needs the `bot` grant and returns a one-time `https://t.me/<bot>?start=…` link, valid for 10 minutes and shown only there; `503` when the deployment has no bot username. `DELETE` unlinks the account and ends unused links; `404` when there is neither. |
| `GET/POST /v1/telegram/channel/join` | web session | `POST` needs the `channel` grant and an active binding: `201` for a new request, `200` for the open one, `409` when no channel is configured, the bot's rights in it are not confirmed yet, no account is linked, or a previous membership is still being removed. An open request is answered with `200` even while the rights are not confirmed. Poll `GET` for the invite link, which only its own user sees. |
| `GET/POST /v1/rules`, `PUT/DELETE /v1/rules/{id}` | web session, or a key with `settings` | Personal rules. Creating and editing need the `bot` grant; listing and deleting do not. At most 20 per user (`409`). Another user's rule and a shared rule are `404`. |
| `GET /v1/deliveries` | web session, or a key with `settings` | The caller's personal deliveries only. |
| `GET/POST /v1/admin/rules`, `PUT/DELETE /v1/admin/rules/{id}` | admin web session | Shared rules, delivered to the channel. A personal rule is `404` here. |
| `GET/PUT /v1/admin/telegram/channel`, `GET /v1/admin/telegram/members`, `GET /v1/admin/deliveries` | admin web session | The channel with the bot's rights and the sender state, the memberships without invite links, and every delivery. |
| `DELETE /v1/admin/users/{id}/telegram` | admin web session | Unlinks a user's Telegram account and ends the user's unused links, also for a disabled user, whose account nobody else can link until then. `404` when there is neither. |

- A `PUT` of a rule replaces it whole (an omitted optional field takes its default) and raises `rule_version`. A deleted rule leaves the lists at once; its deliveries stay readable. A rule whose preset or size the deployment no longer offers has `valid: false` and a `reason`, and never matches.
- `threshold` and `rearm_below` are decimal strings with an optional minus sign, at most 18 integer and 8 fractional digits, without an exponent. Unknown fields, assets, venues, presets and sizes are refused with `400`, and so is a single-venue filter, which no route could match.
- Lists take `limit` (1 to 100, default 50) and `after`, the `next` of the previous page; `null` marks the last page. Deliveries and members come newest first, rules oldest first. Deliveries are kept for 30 days and removed memberships for 7.
- `unknown` in the delivery log means the message may or may not have arrived. Show it as such: it is neither a success nor a failure, and it is not retried.
- **Channel access.** Once a user's `channel` grant, account or binding is revoked, the user is removed from the channel within 10 s, as long as the bot keeps its rights. The bound is per user: removing many at once is subject to Telegram's rate limits and takes longer, and a removal that fails is shown to the admin as `revoke_failed` and retried.
- **Changing the channel.** `PUT /v1/admin/telegram/channel` answers `409` when it would set a different channel or clear it while any membership is not `removed`. Remove the `channel` grants, wait until every member is `removed`, then change it. Setting the same channel again always succeeds. After a change, joins are refused and channel alerts wait until the notifier has confirmed the bot's rights in the new channel.
- **The `settings` scope of a key** covers the caller's rules and deliveries. A key that had `settings` before these endpoints existed gains them with the deployment. Delivery payloads contain signal data, so a key with only `settings` can read that data without `read`.
- Limits per user and replica, answered with `429` and `Retry-After`: binding links 5 at once, then one every 2 minutes; rule changes and join requests share 10 at once, then one every 6 s. Unlinking has no limit.

## Books, time and identity

Levels have exact quote-per-base price and available base quantity. Bids descend, asks ascend, with unique prices. Ready books have two nonempty sides and an exchange timestamp. Invalidation clears both sides, includes the reason, and preserves the latest available source metadata. `source_sequence` maps native field names to lossless strings. Only the venue's continuity rule permits an adapter to mark a snapshot ready. Book versions advance within one connection epoch. Stable base **and** quote IDs must match across the two legs. Native symbols are display and adapter identifiers. The synthetic example uses `synthetic:BTC` and `synthetic:USDT`.

UTC times are integer Unix milliseconds. Counters and times fit exactly in the JSON interoperable integer range. `source_time_ms` is exchange event time; `received_at_ms` is local capture time. A publisher checks continuity, clock offset and future timestamps before marking a book eligible. Record monotonic elapsed time locally when scheduling expiry. At decision time, reject either leg if its age exceeds `max_age_ms`, or the absolute source-time difference exceeds `max_leg_difference_ms`. Derive the last eligible millisecond from the earlier leg expiry. The demo's 100 ms cadence allows age through 500 ms and a leg difference through 200 ms. Live limits require admitted data and measurements.

## Money and reproducibility

Amounts and prices are decimal strings in ordinary base-10 notation with a decimal point when needed. Sizes are base units, costs and results are quote units; `rate_fraction` is a fraction and the return field is a percentage. Use decimal arithmetic throughout and quantize executable quantities down to the venue's quantity step. A fill must meet both venues' applicable quantity and notional minima. Unknown limits require an explicit applicable rule before publishing an active signal. Keep the native levels and consume asks and bids in book order through the reported filled quantities. Unobserved depth contributes no liquidity. `levels` records the source levels available for this calculation, including the available quantity at the last partially consumed level.

`requested_quote` is the buy budget including fees debited in quote on the buy side. `filled_base` and `gross_quote` are the executed quantity and integral of observed levels on each leg. `fill=partial` identifies a depth-limited downsizing; step rounding alone can leave dust in a full-size evaluation. The `prefunded` amounts are the required quote balance on the buy venue and base balance on the sell venue. A separate fee asset additionally requires the reported fee balance on its venue. Balances are assumptions.

Each fee records its amount, currency, nominal taker fraction and quote value per unit of fee currency. Quote has rate 1. A buy fee withheld in base reduces the saleable quantity. A sell fee charged in base increases the base balance required, constraining that quantity in the completed route. A buy quote fee increases outlay. A sell quote fee reduces proceeds. Debit other fee assets once at their recorded conversion rate. Price impact is already included in the level walk. A fee conversion without supporting data, incompatible asset IDs, or a non-comparable route suppresses the active signal. Record the actual fee after the preset's documented rounding; the exact fee flow is authoritative. Version the fee schedule, conversion assumptions and price/quantity rules with the preset/model and catalog.

For the ordinary matched route, net quote profit equals sell gross proceeds less buy gross cost, separately debited quote-equivalent fees, execution buffer and rebalancing allocation. A fee already reflected in reduced saleable quantity is not deducted again. Residual unsold base does not count as realized quote. The return is 100 times net quote profit divided by the reported purchase outlay, which includes quote debited for the purchase and its fees paid separately. Display rounding belongs to the consumer. Specify the precision of any nonterminating return and applicable fee rounding in the model version. The example model uses exact fee flows and rounds repeating percentages half-even to eight fractional places. Unestimated costs must be identified in `assumptions`; a zero allocation represents only the specified scenario. Elapsed opportunity duration is `last_seen_ms - first_seen_ms` for an active episode; on withdrawal use the terminal time, bounded by last eligibility for stale data.

## Compatibility and verification

REST fixes the major version in the path. Transport names and discriminators fix it on the wire. A v1 producer may add optional fields with compatible meaning; consumers ignore unknown fields. Changes to required fields, units, enum meanings, existing discriminators or cursor semantics require a new major version. Introduce a new event kind on a distinct versioned subject or negotiated stream version.

Under `examples/valid` and `examples/invalid`, the filename matching each wire type is the published example pair. Every negative case contains valid JSON with one required member omitted.

| Event | Missing member in its rejected example |
| --- | --- |
| book.state.v1 | book_version |
| signal.upsert.v1 | signal.episode_id |
| signal.withdraw.v1 | reason |
| signal.epoch.v1 | at_ms |
| stream.snapshot.v1 | cursor |
| stream.change.v1 | change |

The valid `book-invalid-state.json` models a successfully delivered invalidation. The valid `empty-snapshot.json` models zero active signals. The alternate update in `updated-upsert.json` retains the episode and advances its revision. A subsequent occurrence in `new-episode.json` starts a new episode with fresh book versions. In the nonempty example snapshot, demo-1 revision 1 has 100 USDT purchase outlay and 102 USDT gross proceeds under the synthetic zero-fee preset. Applying the subsequent change at cursor 11 withdraws it after the older leg expires.

From the repository root, install `qa/contracts/requirements.txt` in a Python virtual environment, then run `python qa/contracts/check.py`. The command checks local references, OpenAPI 3.1, the Draft 2020-12 schemas and event examples. The independent financial reference cases are a separate input to stage acceptance.
