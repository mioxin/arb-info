-- Queries of the notifier process (role arb_notifier).

-- name: ConsumerOffset :one
SELECT stream_seq FROM arb.notify_consumer_offset
WHERE consumer = $1
FOR UPDATE;

-- name: SaveConsumerOffset :exec
INSERT INTO arb.notify_consumer_offset (consumer, stream_seq)
VALUES ($1, $2)
ON CONFLICT (consumer) DO UPDATE
SET stream_seq = EXCLUDED.stream_seq;

-- name: InsertStreamGap :exec
INSERT INTO arb.notify_stream_gaps (from_seq, to_seq, lost_count)
VALUES ($1, $2, $3);

-- name: PartitionEpoch :one
-- Epoch 0 means "no stored epoch", exactly like a missing row (see the
-- history consumer's PartitionEpoch).
SELECT epoch FROM arb.notify_partition_epochs
WHERE partition = $1;

-- name: RaisePartitionEpoch :exec
INSERT INTO arb.notify_partition_epochs (partition, epoch)
VALUES ($1, $2)
ON CONFLICT (partition) DO UPDATE
SET epoch = EXCLUDED.epoch
WHERE arb.notify_partition_epochs.epoch <= EXCLUDED.epoch;

-- name: RecordFenced :exec
INSERT INTO arb.notify_partition_epochs (partition, epoch, fenced_count, last_fenced_seq)
VALUES ($1, 0, 1, $2)
ON CONFLICT (partition) DO UPDATE
SET fenced_count    = arb.notify_partition_epochs.fenced_count + 1,
    last_fenced_seq = EXCLUDED.last_fenced_seq;

-- name: EligibleRules :many
-- The enabled, non-deleted rules that may alert right now: a personal rule
-- whose owner is enabled, holds the bot grant and has an active binding,
-- or a channel rule while a channel is configured. The claim re-checks
-- all of it; this only decides whether a delivery is inserted.
SELECT r.rule_id, r.rule_version, r.owner_user_id, r.target, r.preset_version, r.requested_quote,
       r.assets, r.venues, r.metric, r.threshold::text AS threshold,
       COALESCE(r.rearm_below, r.threshold)::text AS rearm_below, r.min_interval_s
FROM arb.notify_rules r
WHERE r.deleted_at IS NULL AND r.enabled
  AND CASE r.target
      WHEN 'bot' THEN
          EXISTS (SELECT FROM arb.users u WHERE u.user_id = r.owner_user_id AND u.disabled_at IS NULL)
          AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = r.owner_user_id AND g.scope = 'bot')
          AND EXISTS (SELECT FROM arb.telegram_bindings b WHERE b.user_id = r.owner_user_id AND b.state = 'active')
      ELSE
          EXISTS (SELECT FROM arb.telegram_settings s WHERE s.id = 1 AND s.channel_chat_id IS NOT NULL)
      END
ORDER BY r.rule_id;

-- name: RuleStatesForUpdate :many
SELECT * FROM arb.notify_rule_state
WHERE episode_id = sqlc.arg(episode_id) AND rule_id = ANY(sqlc.arg(rule_ids)::uuid[])
ORDER BY rule_id
FOR UPDATE;

-- name: SaveRuleState :exec
INSERT INTO arb.notify_rule_state (
    rule_id, episode_id, rule_version, route_key, partition, owner_epoch, last_revision, above, closed
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, false)
ON CONFLICT (rule_id, episode_id) DO UPDATE
SET rule_version  = EXCLUDED.rule_version,
    route_key     = EXCLUDED.route_key,
    partition     = EXCLUDED.partition,
    owner_epoch   = EXCLUDED.owner_epoch,
    last_revision = EXCLUDED.last_revision,
    above         = EXCLUDED.above,
    closed        = false,
    updated_at    = now();

-- name: RecentlyAttempted :one
-- Whether a delivery of the rule and route was attempted (sending, sent or
-- unknown) less than min_interval_s ago: such an attempt suppresses a new
-- crossing. Pending, superseded, expired, revoked, suppressed and failed
-- deliveries never count.
SELECT EXISTS (
    SELECT FROM arb.notify_deliveries
    WHERE rule_id = sqlc.arg(rule_id) AND route_key = sqlc.arg(route_key)
      AND state IN ('sending', 'sent', 'unknown')
      AND attempt_started_at > now() - make_interval(secs => sqlc.arg(min_interval_s)::integer)
)::boolean AS attempted;

-- name: InsertDelivery :execrows
INSERT INTO arb.notify_deliveries (
    rule_id, rule_version, route_key, episode_id, arming_revision, payload_revision,
    target, user_id, payload, calculated_at_ms, expires_at_ms, min_remaining_ms
) VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (rule_id, rule_version, episode_id, arming_revision) DO NOTHING;

-- name: RefreshDelivery :execrows
-- A later upsert of an armed episode keeps the unsent delivery current; a
-- replayed older revision changes nothing.
UPDATE arb.notify_deliveries
SET payload          = sqlc.arg(payload),
    calculated_at_ms = sqlc.arg(calculated_at_ms),
    expires_at_ms    = sqlc.arg(expires_at_ms),
    payload_revision = sqlc.arg(revision),
    updated_at       = now()
WHERE episode_id = sqlc.arg(episode_id) AND rule_id = sqlc.arg(rule_id)
  AND rule_version = sqlc.arg(rule_version)
  AND state IN ('pending', 'retry_wait') AND payload_revision < sqlc.arg(revision);

-- name: SupersedeRuleEpisode :execrows
UPDATE arb.notify_deliveries
SET state = 'superseded', updated_at = now()
WHERE episode_id = $1 AND rule_id = $2 AND state IN ('pending', 'retry_wait');

-- name: CloseEpisodeStates :execrows
-- A withdrawal closes the episode for every rule.
UPDATE arb.notify_rule_state
SET closed = true, above = false, last_revision = GREATEST(last_revision, sqlc.arg(revision)), updated_at = now()
WHERE partition = sqlc.arg(partition) AND episode_id = sqlc.arg(episode_id) AND NOT closed;

-- name: CloseOlderEpisodeStates :many
-- A marker raise closes the partition's episodes of older epochs.
UPDATE arb.notify_rule_state
SET closed = true, above = false, updated_at = now()
WHERE partition = sqlc.arg(partition) AND NOT closed AND owner_epoch < sqlc.arg(epoch)
RETURNING episode_id;

-- name: SupersedeEpisodes :execrows
UPDATE arb.notify_deliveries
SET state = 'superseded', updated_at = now()
WHERE episode_id = ANY(sqlc.arg(episode_ids)::text[]) AND state IN ('pending', 'retry_wait');

-- name: SweepDue :many
-- Classifies due deliveries that can no longer be sent, in the order of
-- the delivery state machine: superseded (rule deleted, disabled or
-- edited), revoked (grant, user, binding or channel), suppressed (the rule
-- and route were attempted within min_interval_s), expired, failed (the
-- attempt budget is spent: retries_exhausted). Times come from the
-- caller's clock. Rows that can
-- still be sent stay due and are never locked: verdicts are computed
-- first, and only a batch of classified rows is locked (skipping rows a
-- sender holds) and rechecked on its current version, so a concurrent
-- refresh of the expiry or a claim wins.
WITH verdicts AS (
    SELECT d.delivery_id, d.next_attempt_at,
        CASE
            WHEN r.deleted_at IS NOT NULL OR NOT r.enabled OR r.rule_version <> d.rule_version
                THEN 'superseded'
            WHEN d.target = 'bot' AND NOT (
                    EXISTS (SELECT FROM arb.users u WHERE u.user_id = d.user_id AND u.disabled_at IS NULL)
                    AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = d.user_id AND g.scope = 'bot')
                    AND EXISTS (SELECT FROM arb.telegram_bindings b WHERE b.user_id = d.user_id AND b.state = 'active'))
                THEN 'revoked'
            WHEN d.target = 'channel' AND NOT EXISTS (
                    SELECT FROM arb.telegram_settings s
                    WHERE s.id = 1 AND s.channel_chat_id IS NOT NULL AND s.rights_ok)
                THEN 'revoked'
            WHEN EXISTS (
                    SELECT FROM arb.notify_deliveries a
                    WHERE a.rule_id = d.rule_id AND a.route_key = d.route_key
                      AND a.state IN ('sending', 'sent', 'unknown')
                      AND a.attempt_started_at > sqlc.arg(now)::timestamptz - make_interval(secs => r.min_interval_s))
                THEN 'suppressed'
            WHEN d.expires_at_ms <= sqlc.arg(now_ms)::bigint + d.min_remaining_ms
                THEN 'expired'
            WHEN d.attempts >= sqlc.arg(max_attempts)::integer
                THEN 'failed'
        END AS verdict
    FROM arb.notify_deliveries d
    JOIN arb.notify_rules r ON r.rule_id = d.rule_id
    WHERE d.state IN ('pending', 'retry_wait') AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
),
due AS (
    SELECT v.delivery_id, v.verdict FROM verdicts v
    WHERE v.verdict IS NOT NULL
    ORDER BY v.next_attempt_at
    LIMIT sqlc.arg(batch)
),
locked AS (
    SELECT d.delivery_id, due.verdict
    FROM arb.notify_deliveries d
    JOIN due ON due.delivery_id = d.delivery_id
    WHERE d.state IN ('pending', 'retry_wait') AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
      AND (due.verdict <> 'expired' OR d.expires_at_ms <= sqlc.arg(now_ms)::bigint + d.min_remaining_ms)
    FOR UPDATE OF d SKIP LOCKED
)
UPDATE arb.notify_deliveries AS d
SET state = locked.verdict, updated_at = now(),
    last_error = CASE WHEN locked.verdict = 'failed' THEN 'retries_exhausted' ELSE d.last_error END
FROM locked
WHERE d.delivery_id = locked.delivery_id
RETURNING d.delivery_id, d.state;

-- name: DeleteDeliveriesBefore :execrows
DELETE FROM arb.notify_deliveries AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.notify_deliveries AS s WHERE s.created_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);

-- name: DeleteClosedStatesBefore :execrows
DELETE FROM arb.notify_rule_state AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.notify_rule_state AS s WHERE s.closed AND s.updated_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);

-- name: DeleteStreamGapsBefore :execrows
DELETE FROM arb.notify_stream_gaps AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.notify_stream_gaps AS s WHERE s.detected_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);

-- name: StoredOffset :one
SELECT stream_seq FROM arb.notify_consumer_offset
WHERE consumer = $1;

-- name: DeliveryCounts :many
SELECT state, count(*) AS deliveries FROM arb.notify_deliveries
GROUP BY state
ORDER BY state;

-- name: OldestDue :one
-- The age of the oldest delivery still waiting to be sent, 0 for none.
SELECT COALESCE((extract(epoch FROM now() - min(created_at)) * 1000)::bigint, 0)::bigint AS age_ms
FROM arb.notify_deliveries
WHERE state IN ('pending', 'retry_wait');

-- name: FencedTotal :one
SELECT COALESCE(sum(fenced_count), 0)::bigint AS fenced FROM arb.notify_partition_epochs;

-- name: SweepStaleSends :execrows
-- A claim older than the send timeout plus the leader overlap bound has
-- no live sender left: its outcome is unknown, and it is never resent.
UPDATE arb.notify_deliveries
SET state = 'unknown', last_error = 'send outcome unavailable', updated_at = now()
WHERE state = 'sending' AND attempt_started_at < sqlc.arg(cutoff);

-- name: DueCandidates :many
-- The oldest due delivery of each chat while the sender runs, oldest
-- first, without claiming anything. The chat comes from the row's target:
-- the owner's active binding, or the configured channel.
SELECT c.delivery_id, c.target, c.chat::bigint AS chat_id
FROM (
    SELECT DISTINCT ON (chat)
        d.delivery_id, d.target, d.next_attempt_at,
        CASE WHEN d.target = 'channel' THEN s.channel_chat_id ELSE b.chat_id END AS chat
    FROM arb.notify_deliveries d
    JOIN arb.telegram_settings s ON s.id = 1
    LEFT JOIN arb.telegram_bindings b ON d.target = 'bot' AND b.user_id = d.user_id AND b.state = 'active'
    WHERE s.sender_state = 'running'
      AND d.state IN ('pending', 'retry_wait') AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
    ORDER BY chat, d.next_attempt_at, d.delivery_id
) c
WHERE c.chat IS NOT NULL
ORDER BY c.next_attempt_at, c.delivery_id
LIMIT sqlc.arg(batch);

-- name: ClaimDelivery :one
-- Claims one due delivery for a send to chat_id, re-checking at the
-- effect boundary everything that may have changed since it was read:
-- the rule and its version, expiry with the delivery's minimum remaining
-- validity, the owner's grant, account and binding to that same chat (or
-- the configured channel with the bot's rights), the running sender, and
-- send-time suppression by an attempted delivery of the rule and route
-- within min_interval_s. Rights checked before the channel last changed
-- are another channel's: rights_ok counts only when the check is not older
-- than updated_at, here and below. The sweep ignores that, so deliveries
-- wait for the next check instead of being revoked.
UPDATE arb.notify_deliveries AS d
SET state = 'sending', attempts = d.attempts + 1, attempt_started_at = sqlc.arg(now)::timestamptz,
    chat_id = sqlc.arg(chat_id)::bigint, updated_at = now()
FROM arb.notify_rules r, arb.telegram_settings s
WHERE d.delivery_id = sqlc.arg(delivery_id) AND r.rule_id = d.rule_id AND s.id = 1
  AND d.state IN ('pending', 'retry_wait') AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
  AND d.attempts < sqlc.arg(max_attempts)::integer
  AND s.sender_state = 'running'
  AND r.deleted_at IS NULL AND r.enabled AND r.rule_version = d.rule_version
  AND d.expires_at_ms > sqlc.arg(now_ms)::bigint + d.min_remaining_ms
  AND CASE d.target
      WHEN 'bot' THEN
          EXISTS (SELECT FROM arb.users u WHERE u.user_id = d.user_id AND u.disabled_at IS NULL)
          AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = d.user_id AND g.scope = 'bot')
          AND EXISTS (SELECT FROM arb.telegram_bindings b
                      WHERE b.user_id = d.user_id AND b.state = 'active' AND b.chat_id = sqlc.arg(chat_id)::bigint)
      ELSE s.channel_chat_id = sqlc.arg(chat_id)::bigint AND s.rights_ok AND s.rights_checked_at >= s.updated_at
      END
  AND NOT EXISTS (
      SELECT FROM arb.notify_deliveries a
      WHERE a.rule_id = d.rule_id AND a.route_key = d.route_key AND a.delivery_id <> d.delivery_id
        AND a.state IN ('sending', 'sent', 'unknown')
        AND a.attempt_started_at > sqlc.arg(now)::timestamptz - make_interval(secs => r.min_interval_s))
RETURNING d.attempts, d.attempt_started_at, d.user_id, d.expires_at_ms, d.min_remaining_ms, d.payload;

-- name: FinishDelivery :execrows
-- Writes the outcome of one claim. The fence (still sending, same attempt
-- number and start) makes a stale writer change nothing. A halted send
-- returns its attempt (refund 1).
UPDATE arb.notify_deliveries
SET state               = sqlc.arg(state)::text,
    last_error          = sqlc.narg(last_error),
    next_attempt_at     = sqlc.arg(next_attempt_at),
    attempts            = attempts - sqlc.arg(refund)::integer,
    telegram_message_id = sqlc.narg(message_id),
    sent_at             = CASE WHEN sqlc.arg(state)::text = 'sent' THEN sqlc.arg(now)::timestamptz END,
    latency_ms          = CASE WHEN sqlc.arg(state)::text = 'sent' THEN sqlc.arg(now_ms)::bigint - calculated_at_ms END,
    updated_at          = now()
WHERE delivery_id = sqlc.arg(delivery_id) AND state = 'sending'
  AND attempts = sqlc.arg(attempts) AND attempt_started_at = sqlc.arg(attempt_started_at);

-- name: BlockBinding :exec
-- The user blocked the bot (403): the identity stays proven, so channel
-- membership is kept; a new /start reactivates the binding.
UPDATE arb.telegram_bindings
SET state = 'blocked', updated_at = now()
WHERE user_id = sqlc.arg(user_id) AND chat_id = sqlc.arg(chat_id) AND state = 'active';

-- name: ChannelRightsLost :exec
UPDATE arb.telegram_settings
SET rights_ok = false, rights_error = sqlc.arg(reason), rights_checked_at = clock_timestamp()
WHERE id = 1 AND channel_chat_id = sqlc.arg(chat_id);

-- name: SetSenderState :one
-- Records the sender state and returns the previous one, so a change can
-- be audited.
WITH previous AS (
    SELECT sender_state FROM arb.telegram_settings WHERE id = 1 FOR UPDATE
)
UPDATE arb.telegram_settings AS s
SET sender_state = sqlc.arg(state), sender_error = sqlc.narg(error), sender_checked_at = sqlc.arg(now)
FROM previous
WHERE s.id = 1
RETURNING previous.sender_state AS previous_state;

-- name: DisableSender :exec
-- No bot token: nothing is sent and nothing about the channel is known.
UPDATE arb.telegram_settings
SET sender_state = 'disabled', sender_error = NULL, sender_checked_at = sqlc.arg(now),
    rights_ok = false, rights_error = NULL
WHERE id = 1;

-- name: RecordAudit :exec
-- The only way for arb_notifier to write the audit. The function (migration
-- 00009) refuses any action but the notifier's own and derives the actor.
SELECT arb.record_notifier_audit(sqlc.arg(action), sqlc.arg(target), sqlc.arg(detail));

-- name: ConsumeBindingToken :one
-- Consumes an unexpired, unused binding token of an enabled user with the
-- bot grant, atomically: a concurrent consumer finds it used.
UPDATE arb.telegram_binding_tokens AS t
SET consumed_at = sqlc.arg(now)
FROM arb.users u
WHERE t.token_hash = sqlc.arg(token_hash) AND t.consumed_at IS NULL AND t.expires_at > sqlc.arg(now)
  AND u.user_id = t.user_id AND u.disabled_at IS NULL
  AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = t.user_id AND g.scope = 'bot')
RETURNING t.user_id, u.username;

-- name: LockTelegramAccount :exec
-- Serializes bindings of one Telegram account until the transaction ends.
SELECT pg_advisory_xact_lock(hashtextextended('arb.telegram_account:' || sqlc.arg(telegram_user_id)::bigint::text, 0));

-- name: AccountBoundElsewhere :one
SELECT EXISTS (
    SELECT FROM arb.telegram_bindings
    WHERE telegram_user_id = sqlc.arg(telegram_user_id) AND user_id <> sqlc.arg(user_id)
      AND state IN ('active', 'blocked')
)::boolean AS bound;

-- name: BoundAccountForUpdate :one
SELECT telegram_user_id FROM arb.telegram_bindings
WHERE user_id = sqlc.arg(user_id)
FOR UPDATE;

-- name: UpsertBinding :exec
-- Binds the user's private chat; a binding of another account is replaced
-- (the reconciler then removes that account from the channel).
INSERT INTO arb.telegram_bindings (user_id, telegram_user_id, telegram_username, chat_id, state)
VALUES (sqlc.arg(user_id), sqlc.arg(telegram_user_id), sqlc.narg(username), sqlc.arg(telegram_user_id), 'active')
ON CONFLICT (user_id) DO UPDATE
SET telegram_user_id  = EXCLUDED.telegram_user_id,
    telegram_username = EXCLUDED.telegram_username,
    chat_id           = EXCLUDED.chat_id,
    state             = 'active',
    bound_at          = now(),
    updated_at        = now();

-- name: ChannelSettings :one
SELECT channel_chat_id, updated_at FROM arb.telegram_settings WHERE id = 1;

-- name: SaveChannelRights :exec
-- Stores the rights check of the channel it was made for; a channel the
-- admin changed meanwhile is checked again. The time is PostgreSQL's, like
-- updated_at, with which it is compared: the notifier's clock, if ahead,
-- would let an old channel's check pass for the new one.
UPDATE arb.telegram_settings
SET channel_title = sqlc.narg(title), rights = sqlc.arg(rights), rights_ok = sqlc.arg(rights_ok),
    rights_error = sqlc.narg(rights_error), rights_checked_at = clock_timestamp()
WHERE id = 1 AND channel_chat_id IS NOT DISTINCT FROM sqlc.narg(channel_chat_id);

-- name: IssuedMembershipForJoin :one
-- The issued membership a join request may be approved for: the
-- configured channel with the bot's rights, the same Telegram account and
-- link, an unexpired link, and a user who still holds the channel grant
-- with that account bound.
SELECT m.membership_id
FROM arb.channel_memberships m
JOIN arb.telegram_settings s ON s.id = 1
WHERE m.telegram_user_id = sqlc.arg(telegram_user_id) AND s.channel_chat_id = sqlc.arg(chat_id)::bigint
  AND s.rights_ok AND s.rights_checked_at >= s.updated_at
  AND m.state = 'link_issued' AND m.link_expires_at > sqlc.arg(now)
  AND (sqlc.arg(invite_link)::text = '' OR m.invite_link = sqlc.arg(invite_link)::text)
  AND EXISTS (SELECT FROM arb.telegram_bindings b JOIN arb.users u ON u.user_id = b.user_id
              WHERE b.user_id = m.user_id AND b.telegram_user_id = m.telegram_user_id
                AND b.state IN ('active', 'blocked') AND u.disabled_at IS NULL)
  AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = m.user_id AND g.scope = 'channel');

-- name: ConfirmMember :one
-- Telegram confirmed the account in the channel: member while the
-- identity and grant still hold, otherwise straight to removal.
UPDATE arb.channel_memberships AS m
SET state = CASE
        WHEN EXISTS (SELECT FROM arb.telegram_bindings b JOIN arb.users u ON u.user_id = b.user_id
                     WHERE b.user_id = m.user_id AND b.telegram_user_id = m.telegram_user_id
                       AND b.state IN ('active', 'blocked') AND u.disabled_at IS NULL)
         AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = m.user_id AND g.scope = 'channel')
        THEN 'member' ELSE 'removing' END,
    last_error = NULL, updated_at = sqlc.arg(now)
WHERE m.membership_id = sqlc.arg(membership_id) AND m.state = 'link_issued'
RETURNING m.user_id, m.state;

-- name: OpenMembershipOfAccount :one
SELECT membership_id, state FROM arb.channel_memberships
WHERE telegram_user_id = sqlc.arg(telegram_user_id) AND state <> 'removed';

-- name: MarkMembershipsRemoving :execrows
-- Removal triggers: the user's bound account differs from the
-- membership's, the binding is absent or revoked (a blocked one still
-- proves the identity), the channel grant is gone, the user is disabled,
-- or a request got no link within 24 hours. An expired issued link is not
-- a trigger here: the account may have joined through it while both the
-- approval response and the member update were lost, so the reconciler
-- asks Telegram first (ExpireMembershipLink).
UPDATE arb.channel_memberships AS m
SET state = 'removing', updated_at = sqlc.arg(now)
WHERE m.state IN ('link_requested', 'link_issued', 'member') AND (
    NOT EXISTS (SELECT FROM arb.telegram_bindings b JOIN arb.users u ON u.user_id = b.user_id
                WHERE b.user_id = m.user_id AND b.telegram_user_id = m.telegram_user_id
                  AND b.state IN ('active', 'blocked') AND u.disabled_at IS NULL)
    OR NOT EXISTS (SELECT FROM arb.grants g WHERE g.user_id = m.user_id AND g.scope = 'channel')
    OR (m.state = 'link_requested' AND m.created_at <= sqlc.arg(now)::timestamptz - interval '24 hours'));

-- name: MembershipsToReconcile :many
-- Work for the reconciler, oldest first: removals; failed removals due
-- for a retry while the bot has its rights, except those the leader holds
-- back with a longer backoff; requests of an active binding that need a
-- link while the bot has its rights; and issued links that expired, to be
-- settled by getChatMember. A failed link step is retried after
-- retry_before.
SELECT m.membership_id, m.user_id, m.telegram_user_id, m.state, m.invite_link, m.link_expires_at,
       s.channel_chat_id::bigint AS channel_chat_id
FROM arb.channel_memberships m
JOIN arb.telegram_settings s ON s.id = 1
WHERE s.channel_chat_id IS NOT NULL AND (
    m.state = 'removing'
    OR (m.state = 'revoke_failed' AND s.rights_ok AND s.rights_checked_at >= s.updated_at
        AND m.updated_at <= sqlc.arg(retry_before)
        AND m.membership_id <> ALL (coalesce(sqlc.arg(backing_off)::bigint[], '{}')))
    OR (m.state = 'link_issued' AND m.link_expires_at <= sqlc.arg(now)
        AND (m.last_error IS NULL OR m.updated_at <= sqlc.arg(retry_before)))
    OR (m.state = 'link_requested' AND s.rights_ok AND s.rights_checked_at >= s.updated_at
        AND (m.last_error IS NULL OR m.updated_at <= sqlc.arg(retry_before))
        AND EXISTS (SELECT FROM arb.telegram_bindings b JOIN arb.users u ON u.user_id = b.user_id
                    WHERE b.user_id = m.user_id AND b.telegram_user_id = m.telegram_user_id
                      AND b.state = 'active' AND u.disabled_at IS NULL)
        AND EXISTS (SELECT FROM arb.grants g WHERE g.user_id = m.user_id AND g.scope = 'channel')))
ORDER BY m.updated_at, m.membership_id
LIMIT sqlc.arg(batch);

-- name: IssueMembershipLink :exec
UPDATE arb.channel_memberships
SET state = 'link_issued', invite_link = sqlc.arg(invite_link), link_expires_at = sqlc.arg(link_expires_at),
    last_error = NULL, updated_at = sqlc.arg(now)
WHERE membership_id = sqlc.arg(membership_id) AND state = 'link_requested';

-- name: LinkFailed :exec
-- A link creation, or the check of an expired link, failed: visible and
-- retried after the backoff.
UPDATE arb.channel_memberships
SET last_error = sqlc.arg(reason), updated_at = sqlc.arg(now)
WHERE membership_id = sqlc.arg(membership_id) AND state IN ('link_requested', 'link_issued');
-- name: ExpireMembershipLink :exec
-- An issued link expired and Telegram shows the account outside the
-- channel: the request ends through the usual removal.
UPDATE arb.channel_memberships
SET state = 'removing', last_error = NULL, updated_at = sqlc.arg(now)
WHERE membership_id = sqlc.arg(membership_id) AND state = 'link_issued';

-- name: ClearInviteLink :exec
UPDATE arb.channel_memberships SET invite_link = NULL
WHERE membership_id = sqlc.arg(membership_id);

-- name: RevokeFailed :exec
UPDATE arb.channel_memberships
SET state = 'revoke_failed', last_error = sqlc.arg(reason), updated_at = sqlc.arg(now)
WHERE membership_id = sqlc.arg(membership_id) AND state IN ('removing', 'revoke_failed');

-- name: MarkMembershipRemoved :one
UPDATE arb.channel_memberships
SET state = 'removed', invite_link = NULL, last_error = NULL, updated_at = sqlc.arg(now)
WHERE membership_id = sqlc.arg(membership_id) AND state IN ('removing', 'revoke_failed')
RETURNING user_id;

-- name: DeleteRemovedMembershipsBefore :execrows
DELETE FROM arb.channel_memberships AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.channel_memberships AS s
    WHERE s.state = 'removed' AND s.updated_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);
-- name: TelegramStatus :one
-- The sender and channel state on /status and in the metrics.
SELECT sender_state, rights_ok, rights_error, (channel_chat_id IS NOT NULL)::boolean AS has_channel
FROM arb.telegram_settings WHERE id = 1;
