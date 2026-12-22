-- Queries of internal/access (docs/decisions/access.md). Every time
-- comparison uses the database clock.

-- name: InvitationUsable :one
SELECT invitation_id FROM arb.invitations
WHERE token_hash = $1 AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > now();

-- name: ConsumeInvitation :one
-- Concurrent consumers serialize on the row lock; after the winner commits
-- the others re-check the predicate and match no row.
UPDATE arb.invitations SET consumed_at = now()
WHERE token_hash = $1 AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > now()
RETURNING invitation_id, role, grants;

-- name: SetInvitationConsumer :exec
UPDATE arb.invitations SET consumed_by = $2 WHERE invitation_id = $1;

-- name: InsertInvitation :one
INSERT INTO arb.invitations (token_hash, role, grants, created_by, expires_at)
VALUES ($1, $2, $3, $4, now() + sqlc.arg(ttl_seconds)::bigint * interval '1 second')
RETURNING invitation_id, expires_at;

-- name: RevokeInvitation :one
UPDATE arb.invitations SET revoked_at = now()
WHERE invitation_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL
RETURNING invitation_id;

-- name: ListInvitations :many
-- Newest first, without token material. Expired rows stay listed until
-- the housekeeping purge, 7 days after expiry; that purge bounds the list
-- (admin-only), so it has no paging.
SELECT invitation_id, role, grants, created_at, expires_at,
       (CASE
            WHEN consumed_at IS NOT NULL THEN 'consumed'
            WHEN revoked_at IS NOT NULL THEN 'revoked'
            WHEN expires_at <= now() THEN 'expired'
            ELSE 'active'
        END)::text AS status
FROM arb.invitations
ORDER BY created_at DESC, invitation_id DESC;

-- name: InsertUser :one
INSERT INTO arb.users (username, password_hash, role)
VALUES ($1, $2, $3)
RETURNING user_id;

-- name: InsertGrants :exec
INSERT INTO arb.grants (user_id, scope, granted_by)
SELECT sqlc.arg(user_id), unnest(sqlc.arg(scopes)::text[]), sqlc.narg(granted_by)
ON CONFLICT DO NOTHING;

-- name: UserForLogin :one
SELECT user_id, password_hash FROM arb.users
WHERE username = $1 AND disabled_at IS NULL;

-- name: UpdatePasswordHash :exec
UPDATE arb.users SET password_hash = $2 WHERE user_id = $1;

-- name: InsertSession :one
INSERT INTO arb.sessions (token_hash, user_id, expires_at)
VALUES ($1, $2, now() + sqlc.arg(ttl_seconds)::bigint * interval '1 second')
RETURNING session_id, expires_at;

-- name: RevokeSession :exec
UPDATE arb.sessions SET revoked_at = now() WHERE session_id = $1 AND revoked_at IS NULL;

-- name: PrincipalBySession :one
SELECT u.user_id, u.username, u.role, s.session_id AS credential_id,
       array(SELECT g.scope FROM arb.grants g WHERE g.user_id = u.user_id ORDER BY g.scope)::text[] AS grants,
       us.preset_version, us.requested_quote
FROM arb.sessions s
JOIN arb.users u ON u.user_id = s.user_id
LEFT JOIN arb.user_settings us ON us.user_id = u.user_id
WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now() AND u.disabled_at IS NULL;

-- name: PrincipalByKey :one
SELECT u.user_id, u.username, u.role, k.key_id AS credential_id, k.scopes,
       array(SELECT g.scope FROM arb.grants g WHERE g.user_id = u.user_id ORDER BY g.scope)::text[] AS grants,
       us.preset_version, us.requested_quote,
       (k.last_used_at IS NULL OR k.last_used_at < now() - interval '1 minute')::boolean AS touch
FROM arb.api_keys k
JOIN arb.users u ON u.user_id = k.user_id
LEFT JOIN arb.user_settings us ON us.user_id = u.user_id
WHERE k.secret_hash = $1 AND k.revoked_at IS NULL AND u.disabled_at IS NULL;

-- name: TouchKey :exec
UPDATE arb.api_keys SET last_used_at = now() WHERE key_id = $1;

-- name: ValidSessions :many
-- Streams opened with these sessions that may stay open.
SELECT s.session_id FROM arb.sessions s
JOIN arb.users u ON u.user_id = s.user_id
WHERE s.session_id = ANY(sqlc.arg(ids)::uuid[])
  AND s.revoked_at IS NULL AND s.expires_at > now() AND u.disabled_at IS NULL;

-- name: ValidStreamKeys :many
-- Streams opened with these keys that may stay open: the key is live, the
-- owner is enabled and still holds the api grant.
SELECT k.key_id FROM arb.api_keys k
JOIN arb.users u ON u.user_id = k.user_id
JOIN arb.grants g ON g.user_id = k.user_id AND g.scope = 'api'
WHERE k.key_id = ANY(sqlc.arg(ids)::uuid[])
  AND k.revoked_at IS NULL AND u.disabled_at IS NULL AND 'read' = ANY(k.scopes);

-- name: LockUser :one
-- Serializes key issuance with grant changes of the same user.
SELECT user_id FROM arb.users WHERE user_id = $1 FOR UPDATE;

-- name: HoldsGrant :one
-- Run after LockUser as its own statement: under READ COMMITTED it then
-- takes a snapshot after the lock wait and sees a grant removal that
-- committed meanwhile.
SELECT EXISTS (SELECT 1 FROM arb.grants WHERE user_id = $1 AND scope = $2)::boolean;

-- name: CountActiveKeys :one
SELECT count(*) FROM arb.api_keys WHERE user_id = $1 AND revoked_at IS NULL;

-- name: InsertKey :one
INSERT INTO arb.api_keys (user_id, name, secret_hash, scopes)
VALUES ($1, $2, $3, $4)
RETURNING key_id, created_at;

-- name: ListKeys :many
-- The newest 100; revoked keys are purged a week after revocation.
SELECT key_id, name, scopes, created_at, revoked_at, last_used_at
FROM arb.api_keys WHERE user_id = $1
ORDER BY created_at DESC, key_id
LIMIT 100;

-- name: RevokeOwnKey :one
UPDATE arb.api_keys SET revoked_at = now()
WHERE key_id = $1 AND user_id = $2 AND revoked_at IS NULL
RETURNING key_id, name, scopes;

-- name: RevokeAnyKey :one
UPDATE arb.api_keys SET revoked_at = now()
WHERE key_id = $1 AND revoked_at IS NULL
RETURNING key_id, user_id;

-- name: GetSettings :one
SELECT preset_version, requested_quote FROM arb.user_settings WHERE user_id = $1;

-- name: PutSettings :exec
INSERT INTO arb.user_settings (user_id, preset_version, requested_quote)
VALUES ($1, $2, $3)
ON CONFLICT (user_id) DO UPDATE
SET preset_version = EXCLUDED.preset_version, requested_quote = EXCLUDED.requested_quote, updated_at = now();

-- name: ListUsers :many
SELECT u.user_id, u.username, u.role, u.disabled_at, u.created_at,
       array(SELECT g.scope FROM arb.grants g WHERE g.user_id = u.user_id ORDER BY g.scope)::text[] AS grants
FROM arb.users u
ORDER BY u.created_at, u.user_id;

-- name: InsertGrant :execrows
INSERT INTO arb.grants (user_id, scope, granted_by)
VALUES ($1, $2, $3)
ON CONFLICT DO NOTHING;

-- name: DeleteGrant :execrows
DELETE FROM arb.grants WHERE user_id = $1 AND scope = $2;

-- name: RevokeUserKeys :execrows
-- Removing the api grant ends every key of the user, so granting it again
-- cannot revive a forgotten or leaked key.
UPDATE arb.api_keys SET revoked_at = now()
WHERE user_id = $1 AND revoked_at IS NULL;

-- name: UserExists :one
SELECT EXISTS (SELECT 1 FROM arb.users WHERE user_id = $1)::boolean;

-- name: LockActiveAdmins :many
SELECT user_id FROM arb.users WHERE role = 'admin' AND disabled_at IS NULL FOR UPDATE;

-- name: DisableUser :execrows
UPDATE arb.users SET disabled_at = now() WHERE user_id = $1 AND disabled_at IS NULL;

-- name: InsertAudit :exec
INSERT INTO arb.access_audit (actor_user_id, action, target, detail)
VALUES ($1, $2, $3, $4);

-- name: DeleteExpiredSessions :execrows
DELETE FROM arb.sessions WHERE expires_at < now() - interval '7 days';

-- name: DeleteExpiredInvitations :execrows
DELETE FROM arb.invitations WHERE expires_at < now() - interval '7 days';

-- name: DeleteRevokedKeys :execrows
DELETE FROM arb.api_keys WHERE revoked_at < now() - interval '7 days';
