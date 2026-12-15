-- +goose Up
-- Exact consumer-role handoff (docs/decisions/partitions.md, "Consumer
-- role"). A heartbeat states whether the session's consumers were pulling
-- when it was written, and a handover or bump remembers the session it
-- displaced, so the next holder can wait until that session reported it
-- stopped instead of inferring it from heartbeat timing.
ALTER TABLE arb.engine_sessions
    ADD COLUMN pulling boolean NOT NULL DEFAULT false;
ALTER TABLE arb.partition_assignments
    ADD COLUMN previous_session text CHECK (previous_session <> '');

-- +goose Down
ALTER TABLE arb.partition_assignments DROP COLUMN previous_session;
ALTER TABLE arb.engine_sessions DROP COLUMN pulling;
