-- +goose Up
-- Accounts, invitations, grants, sessions, API keys, personal settings and
-- the access audit (docs/decisions/access.md). Secrets are stored only as
-- SHA-256 hashes (tokens and keys) or Argon2id PHC strings (passwords).
CREATE TABLE arb.users (
    user_id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    username         text        NOT NULL UNIQUE CHECK (username ~ '^[a-z0-9._-]{3,32}$'),
    password_hash    text        NOT NULL,
    role             text        NOT NULL CHECK (role IN ('admin', 'member')),
    disabled_at      timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE arb.invitations (
    invitation_id  uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash     bytea       NOT NULL UNIQUE,
    role           text        NOT NULL CHECK (role IN ('admin', 'member')),
    grants         text[]      NOT NULL CHECK (grants <@ ARRAY['api', 'bot', 'channel']::text[]),
    created_by     uuid        REFERENCES arb.users (user_id),
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    consumed_by    uuid        REFERENCES arb.users (user_id),
    consumed_at    timestamptz,
    revoked_at     timestamptz,
    CHECK (expires_at > created_at AND expires_at <= created_at + interval '7 days')
);

CREATE TABLE arb.grants (
    user_id     uuid        NOT NULL REFERENCES arb.users (user_id),
    scope       text        NOT NULL CHECK (scope IN ('api', 'bot', 'channel')),
    granted_by  uuid        REFERENCES arb.users (user_id),
    granted_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, scope)
);

CREATE TABLE arb.sessions (
    session_id  uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash  bytea       NOT NULL UNIQUE,
    user_id     uuid        NOT NULL REFERENCES arb.users (user_id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz
);
CREATE INDEX sessions_user ON arb.sessions (user_id);
CREATE INDEX sessions_expires_at ON arb.sessions (expires_at);

CREATE TABLE arb.api_keys (
    key_id        uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       uuid        NOT NULL REFERENCES arb.users (user_id),
    name          text        NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    secret_hash   bytea       NOT NULL UNIQUE,
    scopes        text[]      NOT NULL CHECK (cardinality(scopes) > 0 AND scopes <@ ARRAY['read', 'settings']::text[]),
    created_at    timestamptz NOT NULL DEFAULT now(),
    revoked_at    timestamptz,
    last_used_at  timestamptz
);
CREATE INDEX api_keys_user ON arb.api_keys (user_id);

CREATE TABLE arb.user_settings (
    user_id          uuid        PRIMARY KEY REFERENCES arb.users (user_id),
    preset_version   text        NOT NULL,
    requested_quote  text        NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE arb.access_audit (
    audit_id       bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at             timestamptz NOT NULL DEFAULT now(),
    actor_user_id  uuid,
    action         text        NOT NULL,
    target         text        NOT NULL,
    detail         jsonb       NOT NULL DEFAULT '{}'
);
CREATE INDEX access_audit_at ON arb.access_audit (at);
-- The audit is append-only for the application.
REVOKE UPDATE, DELETE ON arb.access_audit FROM arb_app;

-- +goose Down
DROP TABLE arb.access_audit;
DROP TABLE arb.user_settings;
DROP TABLE arb.api_keys;
DROP TABLE arb.sessions;
DROP TABLE arb.grants;
DROP TABLE arb.invitations;
DROP TABLE arb.users;
