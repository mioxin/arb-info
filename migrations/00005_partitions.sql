-- +goose Up
-- Static calculation-partition ownership (docs/decisions/partitions.md).
-- One row per partition token, plus the reserved row __consumers__ for the
-- single history/projection consumer host. owner is the configured engine
-- instance name; session is the process currently serving the row (NULL
-- while nobody does). epoch only increases: every claim, adoption,
-- handover and bump sets it to at least the PostgreSQL clock in
-- milliseconds, so a restored database cannot hand out an older epoch.
-- The upper bound keeps the decimal epoch below 2^53-1 for JSON readers.
CREATE TABLE arb.partition_assignments (
    partition   text        PRIMARY KEY CHECK (partition <> ''),
    owner       text        NOT NULL CHECK (owner <> ''),
    session     text        CHECK (session <> ''),
    epoch       bigint      NOT NULL CHECK (epoch BETWEEN 1 AND 999999999999999),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- Append-only audit of operator handovers and bumps.
CREATE TABLE arb.partition_handovers (
    id            bigserial   PRIMARY KEY,
    partition     text        NOT NULL,
    action        text        NOT NULL CHECK (action IN ('handover', 'bump')),
    from_owner    text        NOT NULL,
    to_owner      text        NOT NULL,
    epoch         bigint      NOT NULL,
    forced        boolean     NOT NULL DEFAULT false,
    -- The database role that made the change; a dedicated operator role
    -- makes it distinguish operators from engines.
    recorded_by   text        NOT NULL DEFAULT session_user,
    recorded_at   timestamptz NOT NULL DEFAULT now()
);

-- Engine heartbeat, keyed by process session: a handover checks that the
-- target instance is alive, and a consumer-role takeover waits until the
-- previous holder's session has been silent long enough.
CREATE TABLE arb.engine_sessions (
    session       text        PRIMARY KEY CHECK (session <> ''),
    instance      text        NOT NULL CHECK (instance <> ''),
    last_poll_at  timestamptz NOT NULL
);
CREATE INDEX engine_sessions_instance_poll ON arb.engine_sessions (instance, last_poll_at);

-- The ownership epoch each partition's history has been fenced to, and the
-- mutations the fence dropped.
CREATE TABLE arb.signal_partition_epochs (
    partition        text   PRIMARY KEY,
    epoch            bigint NOT NULL CHECK (epoch >= 0),
    fenced_count     bigint NOT NULL DEFAULT 0 CHECK (fenced_count >= 0),
    last_fenced_seq  bigint
);

-- The ownership epoch an episode was opened under (NULL for episodes of
-- earlier releases, read as 0), and the index a fence raise scans. The
-- index is built inside the migration transaction and blocks history
-- writes while it builds; arb.signal_episodes is pruned after 30 days, so
-- the build is short, and the history consumer only stalls meanwhile.
ALTER TABLE arb.signal_episodes ADD COLUMN owner_epoch bigint;
CREATE INDEX signal_episodes_open_by_partition
    ON arb.signal_episodes (partition, expires_at_ms) WHERE withdrawn_at_ms IS NULL;

-- The audit stays append-only for the application role.
REVOKE UPDATE, DELETE ON arb.partition_handovers FROM arb_app;

-- +goose Down
DROP INDEX arb.signal_episodes_open_by_partition;
ALTER TABLE arb.signal_episodes DROP COLUMN owner_epoch;
DROP TABLE arb.signal_partition_epochs;
DROP TABLE arb.engine_sessions;
DROP TABLE arb.partition_handovers;
DROP TABLE arb.partition_assignments;
