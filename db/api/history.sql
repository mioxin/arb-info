-- Read queries of internal/api: the retained signal history.

-- name: ListHistory :many
-- Newest first, keyset on (recorded_at, episode_id, revision). Every filter
-- is optional (NULL). The API's history pool plans each call with its own
-- parameters (plan_cache_mode = force_custom_plan): the NULL checks fold
-- away, the LEFT JOIN is removed when no view filter is set (the asset
-- filter uses the event's own partition), and
-- PostgreSQL chooses per call between walking signal_events_recorded_at
-- backwards and starting from a rare view's episodes (signal_episodes_view).
SELECT ev.episode_id, ev.revision, ev.recorded_at, ev.payload
FROM arb.signal_events AS ev
LEFT JOIN arb.signal_episodes AS ep ON ep.episode_id = ev.episode_id
WHERE (sqlc.narg(preset_version)::text IS NULL OR ep.preset_version = sqlc.narg(preset_version))
  AND (sqlc.narg(requested_quote)::text IS NULL OR ep.requested_quote = sqlc.narg(requested_quote))
  AND (sqlc.narg(partition)::text IS NULL OR ev.partition = sqlc.narg(partition))
  AND (sqlc.narg(from_at)::timestamptz IS NULL OR ev.recorded_at >= sqlc.narg(from_at))
  AND (sqlc.narg(to_at)::timestamptz IS NULL OR ev.recorded_at < sqlc.narg(to_at))
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (ev.recorded_at, ev.episode_id, ev.revision)
          < (sqlc.narg(after_at), sqlc.narg(after_episode)::text, sqlc.narg(after_revision)::bigint))
ORDER BY ev.recorded_at DESC, ev.episode_id DESC, ev.revision DESC
LIMIT sqlc.arg(row_limit);
