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
-- from an older process of the same name, and report the session replaced
-- ('' when the row was free or already held by this same session, e.g. a
-- retried claim whose commit acknowledgement was lost).
WITH prev AS (
    SELECT p.partition, p.session FROM arb.partition_assignments p
    WHERE p.partition = sqlc.arg(partition)::text AND p.owner = sqlc.arg(owner)::text
    FOR UPDATE
)
UPDATE arb.partition_assignments a
SET session = sqlc.arg(session)::text,
    epoch = GREATEST(a.epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
FROM prev
WHERE a.partition = prev.partition
RETURNING a.epoch, COALESCE(NULLIF(prev.session, sqlc.arg(session)::text), '')::text AS previous_session;

-- name: AdoptAssignment :one
-- A poll takes a row handed to this instance, never one a live foreign
-- session holds.
UPDATE arb.partition_assignments
SET session = sqlc.arg(session)::text,
    epoch = GREATEST(epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
WHERE partition = $1 AND owner = $2 AND session IS NULL
RETURNING epoch;

-- name: InstanceAssignments :many
SELECT partition, session, epoch FROM arb.partition_assignments
WHERE owner = $1 ORDER BY partition;

-- name: ConfirmOwnership :one
SELECT EXISTS (
    SELECT 1 FROM arb.partition_assignments
    WHERE partition = $1 AND owner = $2 AND session = sqlc.arg(session)::text AND epoch = $3
);

-- name: Heartbeat :exec
INSERT INTO arb.engine_sessions (session, instance, last_poll_at)
VALUES ($1, $2, clock_timestamp())
ON CONFLICT (session) DO UPDATE SET instance = EXCLUDED.instance, last_poll_at = EXCLUDED.last_poll_at;

-- name: ReleaseSession :execrows
-- A no-op when a newer process already took the rows over.
UPDATE arb.partition_assignments SET session = NULL, updated_at = now()
WHERE session = sqlc.arg(session)::text;

-- name: InstanceHeartbeatAgeMS :one
-- Milliseconds since any session of the instance last polled; no row when
-- none ever did.
SELECT (extract(epoch FROM clock_timestamp() - last_poll_at) * 1000)::bigint AS age_ms
FROM arb.engine_sessions WHERE instance = $1
ORDER BY last_poll_at DESC LIMIT 1;

-- name: SessionHeartbeatAgeMS :one
-- No row when the session never polled (or was pruned).
SELECT (extract(epoch FROM clock_timestamp() - last_poll_at) * 1000)::bigint AS age_ms
FROM arb.engine_sessions WHERE session = sqlc.arg(session)::text;

-- name: HandOver :one
UPDATE arb.partition_assignments
SET owner = sqlc.arg(to_owner)::text, session = NULL,
    epoch = GREATEST(epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
WHERE partition = $1 AND owner = sqlc.arg(from_owner)::text
RETURNING epoch;

-- name: Bump :one
-- Raises the epoch past a stuck fence; the owner re-adopts at a higher one.
UPDATE arb.partition_assignments
SET session = NULL,
    epoch = GREATEST(epoch + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint),
    updated_at = now()
WHERE partition = $1
RETURNING owner, epoch;

-- name: RecordHandover :exec
INSERT INTO arb.partition_handovers (partition, action, from_owner, to_owner, epoch, forced)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: PruneSessions :execrows
DELETE FROM arb.engine_sessions WHERE last_poll_at < clock_timestamp() - interval '1 day';
