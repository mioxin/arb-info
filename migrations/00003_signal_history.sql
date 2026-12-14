-- +goose Up
-- Material lifecycle mutations, keyed by their system-wide identity. The
-- payload is the published JSON: it carries both legs' source levels and
-- cash flows, so a stored revision stays reproducible after the 24-hour L2
-- retention. Revision numbers skip by design: only material changes are
-- stored, and completeness is tracked in signal_history_gaps.
CREATE TABLE arb.signal_events (
    episode_id     text        NOT NULL,
    revision       bigint      NOT NULL CHECK (revision BETWEEN 1 AND 9007199254740991),
    event_type     text        NOT NULL CHECK (event_type IN ('signal.upsert.v1', 'signal.withdraw.v1')),
    epoch          text        NOT NULL,
    partition      text        NOT NULL,
    stream_seq     bigint      NOT NULL,
    event_time_ms  bigint      NOT NULL,
    payload        jsonb       NOT NULL,
    recorded_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (episode_id, revision)
);
CREATE INDEX signal_events_recorded_at ON arb.signal_events (recorded_at);

-- One row per episode, updated by every revision. Summary columns only move
-- forward; the stored_* columns describe the last stored revision and drive
-- the materiality rule.
CREATE TABLE arb.signal_episodes (
    episode_id        text        PRIMARY KEY,
    partition         text        NOT NULL,
    preset_version    text,
    requested_quote   text,
    first_seen_ms     bigint,
    last_seen_ms      bigint,
    last_revision     bigint      NOT NULL,
    expires_at_ms     bigint      NOT NULL,
    withdrawn_at_ms   bigint,
    withdraw_reason   text,
    stored_revision   bigint,
    stored_fill       text,
    stored_net_quote  text,
    stored_at_ms      bigint,
    updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX signal_episodes_updated_at ON arb.signal_episodes (updated_at);

-- Periods the history is known to be incomplete. A publish gap is an
-- interval of mutations the engine could not publish; a stream gap is a
-- range of stream sequences the consumer never received.
CREATE TABLE arb.signal_history_gaps (
    id           bigserial   PRIMARY KEY,
    kind         text        NOT NULL CHECK (kind IN ('publish', 'stream')),
    from_ms      bigint,
    to_ms        bigint,
    from_seq     bigint,
    to_seq       bigint,
    lost_count   bigint      NOT NULL CHECK (lost_count > 0),
    detected_at  timestamptz NOT NULL DEFAULT now(),
    CHECK (kind <> 'publish' OR (from_ms IS NOT NULL AND to_ms >= from_ms)),
    CHECK (kind <> 'stream' OR (from_seq IS NOT NULL AND to_seq >= from_seq))
);
CREATE INDEX signal_history_gaps_detected_at ON arb.signal_history_gaps (detected_at);

-- The last stream sequence each durable consumer committed, so a stream
-- gap is detected across restarts.
CREATE TABLE arb.signal_consumer_offsets (
    consumer    text   PRIMARY KEY,
    stream_seq  bigint NOT NULL CHECK (stream_seq > 0)
);

-- +goose Down
DROP TABLE arb.signal_consumer_offsets;
DROP TABLE arb.signal_history_gaps;
DROP TABLE arb.signal_episodes;
DROP TABLE arb.signal_events;
