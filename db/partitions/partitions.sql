-- Queries of internal/partition (docs/decisions/partitions.md). Epoch
-- arithmetic and every time comparison use the PostgreSQL clock, so only
-- the database host's clock matters.

-- name: SeedAssignment :execrows
-- A row is created once; a changed file never moves an existing owner (that
-- is a handover) and is only reported.
INSERT INTO arb.partition_assignments (partition, owner, epoch)
VALUES ($1, $2, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)
ON CONFLICT (partition) DO NOTHING;

-- name: ListAssignments :many
SELECT partition, owner, session, epoch, updated_at
FROM arb.partition_assignments ORDER BY partition;

-- name: ClaimAssignment :one
-- Start of a process: take every row configured for this instance, also
-- from an older process of the same name. previous_session is the oldest
-- session not yet proven stopped: kept when set (a taker that was still
-- waiting for it is displaced in turn), otherwise the session replaced.
-- It is returned ('' when none, or when it is this same session, e.g. a
-- retried claim whose commit acknowledgement was lost) with the database
-- time of the claim, and cleared only by ClearDisplaced.
WITH prev AS (
    SELECT p.partition, NULLIF(COALESCE(p.previous_session, p.session), sqlc.arg(session)::text) AS displaced
    FROM arb.partition_assignments p
    WHERE p.partition = sqlc.arg(partition)::text AND p.owner = sqlc.arg(owner)::text
    FOR UPDATE
)
UPDATE arb.partition_assignments a
SET session = sqlc.arg(session)::text, previous_session = prev.displaced,
    epoch = GREATEST(a.epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
FROM prev
WHERE a.partition = prev.partition
RETURNING a.epoch, COALESCE(prev.displaced, '')::text AS previous_session,
    clock_timestamp()::timestamptz AS claimed_at;

-- name: AdoptAssignment :one
-- A poll takes a row handed to this instance, never one a live foreign
-- session holds, and reports the oldest session not yet proven stopped
-- ('' when none) with the database time of the adoption.
WITH prev AS (
    SELECT p.partition, NULLIF(p.previous_session, sqlc.arg(session)::text) AS displaced
    FROM arb.partition_assignments p
    WHERE p.partition = sqlc.arg(partition)::text AND p.owner = sqlc.arg(owner)::text AND p.session IS NULL
    FOR UPDATE
)
UPDATE arb.partition_assignments a
SET session = sqlc.arg(session)::text, previous_session = prev.displaced,
    epoch = GREATEST(a.epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
FROM prev
WHERE a.partition = prev.partition
RETURNING a.epoch, COALESCE(prev.displaced, '')::text AS previous_session,
    clock_timestamp()::timestamptz AS claimed_at;

-- name: InstanceAssignments :many
SELECT partition, session, epoch FROM arb.partition_assignments
WHERE owner = $1 ORDER BY partition;

-- name: ConfirmOwnership :one
SELECT EXISTS (
    SELECT 1 FROM arb.partition_assignments
    WHERE partition = $1 AND owner = $2 AND session = sqlc.arg(session)::text AND epoch = $3
);

-- name: Heartbeat :exec
-- pulling is whether the session's consumers pulled when the heartbeat was
-- written, after the poll applied its serve rule.
INSERT INTO arb.engine_sessions (session, instance, last_poll_at, pulling)
VALUES ($1, $2, clock_timestamp(), sqlc.arg(pulling)::boolean)
ON CONFLICT (session) DO UPDATE
SET instance = EXCLUDED.instance, last_poll_at = EXCLUDED.last_poll_at, pulling = EXCLUDED.pulling;

-- name: ReleaseSession :execrows
-- A clean release: the process stopped everything first, so nobody needs
-- to wait for it; a session it was still waiting for stays recorded. A
-- no-op when a newer process already took the rows over.
UPDATE arb.partition_assignments SET session = NULL, updated_at = now()
WHERE session = sqlc.arg(session)::text;

-- name: ClearDisplaced :exec
-- The holder proved the displaced session stopped. Only the consumer role
-- waits on previous_session; partition rows carry it unused.
UPDATE arb.partition_assignments SET previous_session = NULL
WHERE partition = $1 AND session = sqlc.arg(session)::text;

-- name: InstanceHeartbeatAgeMS :one
-- Milliseconds since any session of the instance last polled; no row when
-- none ever did.
SELECT (extract(epoch FROM clock_timestamp() - last_poll_at) * 1000)::bigint AS age_ms
FROM arb.engine_sessions WHERE instance = $1
ORDER BY last_poll_at DESC LIMIT 1;

-- name: SessionState :one
-- The last heartbeat of a session; no row when it never polled (or was
-- pruned).
SELECT last_poll_at, pulling,
    (extract(epoch FROM clock_timestamp() - last_poll_at) * 1000)::bigint AS age_ms
FROM arb.engine_sessions WHERE session = sqlc.arg(session)::text;

-- name: HandOver :one
UPDATE arb.partition_assignments
SET owner = sqlc.arg(to_owner)::text, session = NULL, previous_session = COALESCE(previous_session, session),
    epoch = GREATEST(epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
WHERE partition = $1 AND owner = sqlc.arg(from_owner)::text
RETURNING epoch;

-- name: Bump :one
-- Raises the epoch past a stuck fence; the owner re-adopts at a higher one.
UPDATE arb.partition_assignments
SET session = NULL, previous_session = COALESCE(previous_session, session),
    epoch = GREATEST(epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
WHERE partition = $1
RETURNING owner, epoch;

-- name: RecordHandover :exec
INSERT INTO arb.partition_handovers (partition, action, from_owner, to_owner, epoch, forced)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: PruneSessions :execrows
DELETE FROM arb.engine_sessions WHERE last_poll_at < clock_timestamp() - interval '1 day';
