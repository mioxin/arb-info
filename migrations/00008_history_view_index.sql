-- +goose Up
-- GET /v1/history filtered by a view (preset and size) that few episodes
-- belong to would walk signal_events_recorded_at through every other
-- view's events. With this index PostgreSQL can start from the view's
-- episodes instead and read only their events. The index is built inside
-- the migration transaction and blocks history writes while it builds;
-- arb.signal_episodes is pruned after 30 days, so the build is short.
CREATE INDEX signal_episodes_view ON arb.signal_episodes (preset_version, requested_quote);

-- +goose Down
DROP INDEX arb.signal_episodes_view;
