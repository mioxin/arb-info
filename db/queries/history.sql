-- name: ConsumerOffset :one
SELECT stream_seq FROM arb.signal_consumer_offsets
WHERE consumer = $1
FOR UPDATE;

-- name: SaveConsumerOffset :exec
INSERT INTO arb.signal_consumer_offsets (consumer, stream_seq)
VALUES ($1, $2)
ON CONFLICT (consumer) DO UPDATE
SET stream_seq = EXCLUDED.stream_seq;

-- name: InsertStreamGap :exec
INSERT INTO arb.signal_history_gaps (kind, from_seq, to_seq, lost_count)
VALUES ('stream', $1, $2, $3);

-- name: InsertPublishGap :exec
INSERT INTO arb.signal_history_gaps (kind, from_ms, to_ms, lost_count)
VALUES ('publish', $1, $2, $3);

-- name: EpisodeForUpdate :one
SELECT * FROM arb.signal_episodes
WHERE episode_id = $1
FOR UPDATE;

-- name: InsertEpisode :exec
INSERT INTO arb.signal_episodes (
    episode_id, partition, preset_version, requested_quote,
    first_seen_ms, last_seen_ms, last_revision, expires_at_ms,
    withdrawn_at_ms, withdraw_reason
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: AdvanceEpisode :exec
UPDATE arb.signal_episodes
SET last_revision   = $2,
    preset_version  = COALESCE(preset_version, $3),
    requested_quote = COALESCE(requested_quote, $4),
    first_seen_ms   = COALESCE(first_seen_ms, $5),
    last_seen_ms    = COALESCE($6, last_seen_ms),
    expires_at_ms   = $7,
    withdrawn_at_ms = $8,
    withdraw_reason = $9,
    updated_at      = now()
WHERE episode_id = $1 AND last_revision < $2;

-- name: MarkStored :exec
UPDATE arb.signal_episodes
SET stored_revision  = $2,
    stored_fill      = $3,
    stored_net_quote = $4,
    stored_at_ms     = $5
WHERE episode_id = $1;

-- name: InsertEvent :exec
INSERT INTO arb.signal_events (
    episode_id, revision, event_type, epoch, partition, stream_seq, event_time_ms, payload
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (episode_id, revision) DO NOTHING;

-- name: DeleteEventsBefore :execrows
DELETE FROM arb.signal_events AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.signal_events AS s WHERE s.recorded_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);

-- name: DeleteEpisodesBefore :execrows
DELETE FROM arb.signal_episodes AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.signal_episodes AS s WHERE s.updated_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);

-- name: DeleteGapsBefore :execrows
DELETE FROM arb.signal_history_gaps AS d
WHERE d.ctid IN (
    SELECT s.ctid FROM arb.signal_history_gaps AS s WHERE s.detected_at < sqlc.arg(cutoff) LIMIT sqlc.arg(batch)
);
