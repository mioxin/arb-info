-- Queries of the notify endpoints in the API process (role arb_api).

-- name: InsertAudit :exec
INSERT INTO arb.access_audit (actor_user_id, action, target, detail)
VALUES ($1, $2, $3, $4);

-- name: GetBinding :one
-- The bound Telegram account; a revoked binding is no binding.
SELECT telegram_user_id, telegram_username, state, bound_at
FROM arb.telegram_bindings
WHERE user_id = $1 AND state IN ('active', 'blocked');

-- name: InsertBindingToken :one
INSERT INTO arb.telegram_binding_tokens (token_hash, user_id, expires_at)
VALUES ($1, $2, now() + sqlc.arg(ttl_seconds)::bigint * interval '1 second')
RETURNING expires_at;

-- name: DeleteUnusedBindingTokens :execrows
-- Unlinking also ends the user's unredeemed links. The notifier takes the
-- token before the binding too, so a concurrent /start is ordered here.
DELETE FROM arb.telegram_binding_tokens
WHERE user_id = $1 AND consumed_at IS NULL;

-- name: RevokeBinding :one
UPDATE arb.telegram_bindings
SET state = 'revoked', updated_at = now()
WHERE user_id = $1 AND state IN ('active', 'blocked')
RETURNING telegram_user_id;

-- name: LockRuleOwner :one
-- Serializes rule creation per user, so the rule cap holds. It does not
-- block the notifier's foreign key checks on the user.
SELECT user_id FROM arb.users WHERE user_id = $1 FOR NO KEY UPDATE;

-- name: CountOwnRules :one
-- Run after LockRuleOwner as its own statement: under READ COMMITTED it
-- then sees the rules committed while the lock was awaited.
SELECT count(*) FROM arb.notify_rules
WHERE owner_user_id = $1 AND deleted_at IS NULL;

-- name: InsertRule :one
INSERT INTO arb.notify_rules (
    owner_user_id, target, preset_version, requested_quote, assets, venues,
    metric, threshold, rearm_below, min_interval_s, enabled
) VALUES (
    sqlc.narg(owner_user_id), sqlc.arg(target), sqlc.arg(preset_version), sqlc.arg(requested_quote),
    sqlc.arg(assets), sqlc.arg(venues), sqlc.arg(metric), sqlc.arg(threshold)::text::numeric,
    sqlc.narg(rearm_below)::text::numeric, sqlc.arg(min_interval_s), sqlc.arg(enabled)
)
RETURNING rule_id, rule_version, preset_version, requested_quote, assets, venues, metric,
          threshold::text AS threshold, COALESCE(rearm_below::text, '')::text AS rearm_below,
          min_interval_s, enabled, created_at, updated_at;

-- name: ListOwnRules :many
-- Oldest first; the rule cap bounds the list.
SELECT rule_id, rule_version, preset_version, requested_quote, assets, venues, metric,
       threshold::text AS threshold, COALESCE(rearm_below::text, '')::text AS rearm_below,
       min_interval_s, enabled, created_at, updated_at
FROM arb.notify_rules
WHERE owner_user_id = $1 AND deleted_at IS NULL
ORDER BY created_at, rule_id;

-- name: ListSharedRules :many
-- Oldest first, keyset on (created_at, rule_id).
SELECT rule_id, rule_version, preset_version, requested_quote, assets, venues, metric,
       threshold::text AS threshold, COALESCE(rearm_below::text, '')::text AS rearm_below,
       min_interval_s, enabled, created_at, updated_at
FROM arb.notify_rules
WHERE owner_user_id IS NULL AND deleted_at IS NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (created_at, rule_id) > (sqlc.narg(after_at), sqlc.narg(after_id)::uuid))
ORDER BY created_at, rule_id
LIMIT sqlc.arg(row_limit);

-- Every query on one rule matches its target and owner: a personal scope
-- is ('bot', the caller), the shared one ('channel', NULL), and a table
-- CHECK ties the two columns together, so neither scope reaches a rule of
-- the other.

-- name: UpdateRule :one
-- Every edit is a new rule version: the notifier evaluates it afresh and
-- supersedes the old version's unsent deliveries.
UPDATE arb.notify_rules
SET rule_version    = rule_version + 1,
    preset_version  = sqlc.arg(preset_version),
    requested_quote = sqlc.arg(requested_quote),
    assets          = sqlc.arg(assets),
    venues          = sqlc.arg(venues),
    metric          = sqlc.arg(metric),
    threshold       = sqlc.arg(threshold)::text::numeric,
    rearm_below     = sqlc.narg(rearm_below)::text::numeric,
    min_interval_s  = sqlc.arg(min_interval_s),
    enabled         = sqlc.arg(enabled),
    updated_at      = now()
WHERE rule_id = sqlc.arg(rule_id) AND target = sqlc.arg(target)
  AND owner_user_id IS NOT DISTINCT FROM sqlc.narg(owner_user_id) AND deleted_at IS NULL
RETURNING rule_id, rule_version, preset_version, requested_quote, assets, venues, metric,
          threshold::text AS threshold, COALESCE(rearm_below::text, '')::text AS rearm_below,
          min_interval_s, enabled, created_at, updated_at;

-- name: DeleteRule :execrows
-- Soft: deliveries keep referring to the rule.
UPDATE arb.notify_rules
SET deleted_at = now(), updated_at = now()
WHERE rule_id = sqlc.arg(rule_id) AND target = sqlc.arg(target)
  AND owner_user_id IS NOT DISTINCT FROM sqlc.narg(owner_user_id) AND deleted_at IS NULL;

-- name: ListOwnDeliveries :many
-- Newest first, keyset on delivery_id. notify_deliveries has no user_id
-- index; the user's rules (deleted ones included) lead to their rows
-- through the unique key on (rule_id, ...), one rule at a time, so a page
-- reads the caller's deliveries and nobody else's. LATERAL with OFFSET 0
-- fixes that order: with few users in the log PostgreSQL otherwise scans
-- all of it. A channel delivery has no user_id.
SELECT own.delivery_id, own.rule_id, own.rule_version, own.target, own.state, own.attempts, own.payload,
       own.calculated_at_ms, own.expires_at_ms, own.sent_at, own.latency_ms, own.last_error,
       own.created_at, own.updated_at
FROM arb.notify_rules r
CROSS JOIN LATERAL (
    SELECT d.* FROM arb.notify_deliveries d
    WHERE d.rule_id = r.rule_id AND d.user_id = sqlc.arg(user_id)::uuid
      AND (sqlc.narg(after_id)::bigint IS NULL OR d.delivery_id < sqlc.narg(after_id))
    OFFSET 0
) own
WHERE r.owner_user_id = sqlc.arg(user_id)::uuid
ORDER BY own.delivery_id DESC
LIMIT sqlc.arg(row_limit);

-- name: ListAllDeliveries :many
-- Newest first, keyset on delivery_id (the primary key).
SELECT d.delivery_id, d.rule_id, d.rule_version, d.target, d.state, d.attempts, d.payload,
       d.calculated_at_ms, d.expires_at_ms, d.sent_at, d.latency_ms, d.last_error,
       d.created_at, d.updated_at, d.user_id, u.username, d.telegram_message_id
FROM arb.notify_deliveries d
LEFT JOIN arb.users u ON u.user_id = d.user_id
WHERE sqlc.narg(after_id)::bigint IS NULL OR d.delivery_id < sqlc.narg(after_id)
ORDER BY d.delivery_id DESC
LIMIT sqlc.arg(row_limit);

-- name: GetChannel :one
SELECT channel_chat_id, updated_at, channel_title, rights, rights_ok, rights_error, rights_checked_at,
       sender_state, sender_error, sender_checked_at
FROM arb.telegram_settings WHERE id = 1;

-- name: LockChannelForChange :one
-- With ShareChannelForJoin it orders a channel change against every join.
SELECT channel_chat_id FROM arb.telegram_settings WHERE id = 1 FOR UPDATE;

-- name: ShareChannelForJoin :one
-- Taken before the membership is inserted: a join either commits before a
-- channel change, which then sees its row, or reads the new channel. The
-- channel is ready once the notifier confirmed the bot's rights in it: a
-- check older than the last change is another channel's.
SELECT channel_chat_id, COALESCE(rights_ok AND rights_checked_at >= updated_at, false)::boolean AS ready
FROM arb.telegram_settings WHERE id = 1 FOR SHARE;

-- name: OpenMembershipExists :one
-- Run after LockChannelForChange as its own statement, so its snapshot
-- includes every join that held the lock.
SELECT EXISTS (SELECT FROM arb.channel_memberships WHERE state <> 'removed')::boolean;

-- name: SetChannel :exec
-- Run after LockChannelForChange. now() is the transaction's start, before
-- the lock was won; the time under the lock is later than every rights
-- check stored for the previous channel.
UPDATE arb.telegram_settings
SET channel_chat_id = sqlc.narg(channel_chat_id), updated_by = sqlc.arg(updated_by), updated_at = clock_timestamp()
WHERE id = 1;

-- name: InsertMembership :one
-- No row when the user or the Telegram account has an open membership.
INSERT INTO arb.channel_memberships (user_id, telegram_user_id)
VALUES ($1, $2)
ON CONFLICT DO NOTHING
RETURNING membership_id;

-- name: LatestMembership :one
-- The open membership, or else the last removed one still retained.
SELECT telegram_user_id, state, invite_link, link_expires_at, last_error, created_at, updated_at
FROM arb.channel_memberships
WHERE user_id = $1
ORDER BY (state <> 'removed') DESC, membership_id DESC
LIMIT 1;

-- name: ListMembers :many
-- Newest first, keyset on membership_id. The invite link belongs to its
-- user and is never selected here.
SELECT m.membership_id, m.user_id, u.username, m.telegram_user_id, m.state, m.link_expires_at,
       m.last_error, m.created_at, m.updated_at
FROM arb.channel_memberships m
JOIN arb.users u ON u.user_id = m.user_id
WHERE sqlc.narg(after_id)::bigint IS NULL OR m.membership_id < sqlc.narg(after_id)
ORDER BY m.membership_id DESC
LIMIT sqlc.arg(row_limit);

-- name: PurgeBindingTokens :execrows
DELETE FROM arb.telegram_binding_tokens
WHERE token_hash IN (
    SELECT t.token_hash FROM arb.telegram_binding_tokens t
    WHERE t.expires_at < now() - interval '1 day' OR t.consumed_at < now() - interval '1 day'
    LIMIT sqlc.arg(batch)
);

-- name: PurgeDeletedRules :execrows
-- Rules deleted over 30 days ago, long after any notifier could still hold
-- them in its cache, once their deliveries are gone too. A rule whose row
-- a delivery insert holds right now is skipped.
WITH purgeable AS (
    SELECT r.rule_id FROM arb.notify_rules r
    WHERE r.deleted_at < now() - interval '30 days'
      AND NOT EXISTS (SELECT FROM arb.notify_deliveries d WHERE d.rule_id = r.rule_id)
    LIMIT sqlc.arg(batch)
    FOR UPDATE SKIP LOCKED
)
DELETE FROM arb.notify_rules r USING purgeable p WHERE r.rule_id = p.rule_id;
