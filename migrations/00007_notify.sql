-- +goose Up
-- Notifier schema (docs/contracts/v1/README.md, "Notifier"): Telegram
-- bindings and channel membership, alert rules, the notifier's own fenced
-- consumer bookkeeping and rule state, and the delivery outbox. The tables
-- belong to two least-privilege roles: arb_app (the API) and arb_notifier
-- (the notifier, provisioned by deploy/compose/provision-roles.sql before
-- this migration runs). Neither can forge the other's facts: arb_app cannot
-- write the notifier's offset, fence, rule state or delivery outcomes, and
-- arb_notifier cannot change rules or the admin's channel choice.

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'arb_notifier') THEN
        RAISE EXCEPTION 'arb_notifier role missing: run deploy/compose/provision-roles.sql as superuser before migrating';
    END IF;
END
$$;
-- +goose StatementEnd

-- One-time binding tokens (deep links), stored as SHA-256 only.
CREATE TABLE arb.telegram_binding_tokens (
    token_hash   bytea       PRIMARY KEY,
    user_id      uuid        NOT NULL REFERENCES arb.users (user_id),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    consumed_at  timestamptz,
    CHECK (expires_at > created_at AND expires_at <= created_at + interval '15 minutes')
);

-- One Telegram account per platform user. A revoked row never blocks
-- binding that account to another user.
CREATE TABLE arb.telegram_bindings (
    user_id            uuid        PRIMARY KEY REFERENCES arb.users (user_id),
    telegram_user_id   bigint      NOT NULL,
    telegram_username  text,
    chat_id            bigint      NOT NULL,
    state              text        NOT NULL CHECK (state IN ('active', 'blocked', 'revoked')),
    bound_at           timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX telegram_bindings_bound_account
    ON arb.telegram_bindings (telegram_user_id) WHERE state IN ('active', 'blocked');

-- The singleton channel settings: the admin sets the channel, the notifier
-- records what Telegram reports about it and its own sender state. The row
-- exists from the start, so both sides only update their own columns.
CREATE TABLE arb.telegram_settings (
    id                 smallint    PRIMARY KEY CHECK (id = 1),
    channel_chat_id    bigint,
    updated_by         uuid        REFERENCES arb.users (user_id),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    channel_title      text,
    rights             jsonb,
    rights_ok          boolean     NOT NULL DEFAULT false,
    rights_error       text,
    rights_checked_at  timestamptz,
    sender_state       text        NOT NULL DEFAULT 'disabled'
                                   CHECK (sender_state IN ('running', 'halted', 'disabled')),
    sender_error       text,
    sender_checked_at  timestamptz
);
INSERT INTO arb.telegram_settings (id) VALUES (1);

-- Channel membership, changed only after Telegram confirms it. At most one
-- open row per user and per Telegram account.
CREATE TABLE arb.channel_memberships (
    membership_id     bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id           uuid        NOT NULL REFERENCES arb.users (user_id),
    telegram_user_id  bigint      NOT NULL,
    state             text        NOT NULL DEFAULT 'link_requested'
                                  CHECK (state IN ('link_requested', 'link_issued', 'member',
                                                   'removing', 'revoke_failed', 'removed')),
    invite_link       text,
    link_expires_at   timestamptz,
    last_error        text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX channel_memberships_open_user
    ON arb.channel_memberships (user_id) WHERE state <> 'removed';
CREATE UNIQUE INDEX channel_memberships_open_account
    ON arb.channel_memberships (telegram_user_id) WHERE state <> 'removed';

-- Alert rules on one topology view. Rules are soft-deleted, so a delivery
-- never fails on its foreign key; every edit increments rule_version. A
-- shared channel rule has no owner.
CREATE TABLE arb.notify_rules (
    rule_id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    rule_version     integer     NOT NULL DEFAULT 1 CHECK (rule_version >= 1),
    owner_user_id    uuid        REFERENCES arb.users (user_id),
    target           text        NOT NULL CHECK (target IN ('bot', 'channel')),
    preset_version   text        NOT NULL,
    requested_quote  text        NOT NULL,
    assets           text[]      NOT NULL DEFAULT '{}',
    venues           text[]      NOT NULL DEFAULT '{}',
    metric           text        NOT NULL CHECK (metric IN ('net_profit_quote', 'return_pct')),
    threshold        numeric     NOT NULL,
    rearm_below      numeric,
    min_interval_s   integer     NOT NULL DEFAULT 600 CHECK (min_interval_s BETWEEN 60 AND 86400),
    enabled          boolean     NOT NULL DEFAULT true,
    deleted_at       timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CHECK ((target = 'bot') = (owner_user_id IS NOT NULL)),
    CHECK (rearm_below IS NULL OR rearm_below <= threshold)
);
CREATE INDEX notify_rules_owner ON arb.notify_rules (owner_user_id) WHERE deleted_at IS NULL;

-- Threshold state per (rule, episode). last_revision is the replay guard;
-- closed rows are kept 24 hours, longer than the stream retention. Open
-- rows are never pruned by age: a live armed episode would alert again.
-- An open row whose withdrawal was lost (or whose rule was purged) stays
-- until its partition's next epoch raise closes it; a slow, bounded leak.
-- No foreign key: the API purges deleted rules without touching notifier
-- state. The key leads with the episode, the column every query filters
-- on.
CREATE TABLE arb.notify_rule_state (
    rule_id        uuid        NOT NULL,
    episode_id     text        NOT NULL,
    rule_version   integer     NOT NULL,
    route_key      text        NOT NULL,
    partition      text        NOT NULL,
    owner_epoch    bigint      NOT NULL,
    last_revision  bigint      NOT NULL,
    above          boolean     NOT NULL,
    closed         boolean     NOT NULL DEFAULT false,
    updated_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (episode_id, rule_id)
);
CREATE INDEX notify_rule_state_open_by_partition ON arb.notify_rule_state (partition) WHERE NOT closed;
CREATE INDEX notify_rule_state_closed_at ON arb.notify_rule_state (updated_at) WHERE closed;

-- The delivery outbox and the user-visible delivery log. A delivery is
-- unique per threshold transition; payload_revision is the episode
-- revision its payload and expiry come from, so a replayed older upsert
-- never rewinds them. Nothing is sent without Telegram's message ID.
CREATE TABLE arb.notify_deliveries (
    delivery_id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    rule_id              uuid        NOT NULL REFERENCES arb.notify_rules (rule_id),
    rule_version         integer     NOT NULL,
    route_key            text        NOT NULL,
    episode_id           text        NOT NULL,
    arming_revision      bigint      NOT NULL,
    payload_revision     bigint      NOT NULL,
    target               text        NOT NULL CHECK (target IN ('bot', 'channel')),
    user_id              uuid        REFERENCES arb.users (user_id),
    chat_id              bigint,
    payload              jsonb       NOT NULL,
    calculated_at_ms     bigint      NOT NULL,
    expires_at_ms        bigint      NOT NULL,
    min_remaining_ms     integer     NOT NULL CHECK (min_remaining_ms >= 0),
    state                text        NOT NULL DEFAULT 'pending'
                                     CHECK (state IN ('pending', 'retry_wait', 'sending', 'sent', 'unknown',
                                                      'expired', 'superseded', 'revoked', 'suppressed', 'failed')),
    attempts             integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at      timestamptz NOT NULL DEFAULT now(),
    attempt_started_at   timestamptz,
    telegram_message_id  bigint,
    sent_at              timestamptz,
    latency_ms           bigint,
    last_error           text        CHECK (length(last_error) <= 200),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),
    UNIQUE (rule_id, rule_version, episode_id, arming_revision),
    CHECK (state <> 'sent' OR (telegram_message_id IS NOT NULL AND sent_at IS NOT NULL))
);
CREATE INDEX notify_deliveries_due
    ON arb.notify_deliveries (next_attempt_at) WHERE state IN ('pending', 'retry_wait');
CREATE INDEX notify_deliveries_open_episode
    ON arb.notify_deliveries (episode_id) WHERE state IN ('pending', 'retry_wait');
CREATE INDEX notify_deliveries_attempted
    ON arb.notify_deliveries (rule_id, route_key, attempt_started_at) WHERE state IN ('sending', 'sent', 'unknown');
CREATE INDEX notify_deliveries_sending
    ON arb.notify_deliveries (state, attempt_started_at) WHERE state = 'sending';
CREATE INDEX notify_deliveries_created_at ON arb.notify_deliveries (created_at);

-- The notifier's fenced-offset bookkeeping (internal/signals/fenced), the
-- same shape as the history consumer's.
CREATE TABLE arb.notify_consumer_offset (
    consumer    text   PRIMARY KEY,
    stream_seq  bigint NOT NULL CHECK (stream_seq > 0)
);

CREATE TABLE arb.notify_partition_epochs (
    partition        text   PRIMARY KEY,
    epoch            bigint NOT NULL CHECK (epoch >= 0),
    fenced_count     bigint NOT NULL DEFAULT 0 CHECK (fenced_count >= 0),
    last_fenced_seq  bigint
);

CREATE TABLE arb.notify_stream_gaps (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    from_seq     bigint      NOT NULL,
    to_seq       bigint      NOT NULL,
    lost_count   bigint      NOT NULL CHECK (lost_count > 0),
    detected_at  timestamptz NOT NULL DEFAULT now(),
    CHECK (to_seq >= from_seq)
);
CREATE INDEX notify_stream_gaps_detected_at ON arb.notify_stream_gaps (detected_at);

-- 00002 gives arb_app full DML on every new table; start from nothing and
-- grant exactly the matrix below.
REVOKE ALL ON arb.telegram_binding_tokens, arb.telegram_bindings, arb.telegram_settings,
    arb.channel_memberships, arb.notify_rules, arb.notify_rule_state, arb.notify_deliveries,
    arb.notify_consumer_offset, arb.notify_partition_epochs, arb.notify_stream_gaps
    FROM arb_app;
-- 00002 also gives arb_app USAGE on the identity sequences. Identity
-- inserts need no sequence privilege, so nobody needs it.
REVOKE ALL ON SEQUENCE arb.channel_memberships_membership_id_seq,
    arb.notify_deliveries_delivery_id_seq, arb.notify_stream_gaps_id_seq
    FROM arb_app;

-- arb_app (the API).
GRANT SELECT, INSERT, DELETE ON arb.telegram_binding_tokens TO arb_app;
GRANT SELECT, UPDATE (state, updated_at) ON arb.telegram_bindings TO arb_app;
GRANT SELECT, UPDATE (channel_chat_id, updated_by, updated_at) ON arb.telegram_settings TO arb_app;
GRANT SELECT, INSERT (user_id, telegram_user_id) ON arb.channel_memberships TO arb_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.notify_rules TO arb_app;
GRANT SELECT ON arb.notify_deliveries TO arb_app;

-- arb_notifier (the notifier).
GRANT USAGE ON SCHEMA arb TO arb_notifier;
GRANT SELECT (user_id, username, disabled_at) ON arb.users TO arb_notifier;
GRANT SELECT ON arb.grants TO arb_notifier;
GRANT INSERT ON arb.access_audit TO arb_notifier;
GRANT SELECT, UPDATE (consumed_at) ON arb.telegram_binding_tokens TO arb_notifier;
GRANT SELECT, INSERT, UPDATE ON arb.telegram_bindings TO arb_notifier;
GRANT SELECT, UPDATE (channel_title, rights, rights_ok, rights_error, rights_checked_at,
    sender_state, sender_error, sender_checked_at) ON arb.telegram_settings TO arb_notifier;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.channel_memberships TO arb_notifier;
GRANT SELECT ON arb.notify_rules TO arb_notifier;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.notify_rule_state, arb.notify_deliveries,
    arb.notify_consumer_offset, arb.notify_partition_epochs, arb.notify_stream_gaps TO arb_notifier;

-- +goose Down
-- Dropping the tables drops their grants; the grants on older objects are
-- revoked here. The role itself stays: the operator removes it with
-- DROP OWNED BY arb_notifier; DROP ROLE arb_notifier.
REVOKE ALL ON arb.users, arb.grants, arb.access_audit FROM arb_notifier;
REVOKE USAGE ON SCHEMA arb FROM arb_notifier;
DROP TABLE arb.notify_stream_gaps;
DROP TABLE arb.notify_partition_epochs;
DROP TABLE arb.notify_consumer_offset;
DROP TABLE arb.notify_deliveries;
DROP TABLE arb.notify_rule_state;
DROP TABLE arb.notify_rules;
DROP TABLE arb.channel_memberships;
DROP TABLE arb.telegram_settings;
DROP TABLE arb.telegram_bindings;
DROP TABLE arb.telegram_binding_tokens;
