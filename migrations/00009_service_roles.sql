-- +goose Up
-- One database role per service and operator tool. db/privileges.md lists
-- the owner of every table and the rights of every role; a test compares
-- that list with the database. arb_app was shared by the engine, the API
-- and the operator tools and is the engine's role from here on.

-- +goose StatementBegin
DO $$
BEGIN
    IF (SELECT count(*) FROM pg_roles WHERE rolname IN ('arb_api', 'arb_operator')) < 2 THEN
        RAISE EXCEPTION 'arb_api or arb_operator role missing: run deploy/compose/provision-roles.sql as superuser before migrating';
    END IF;
END
$$;
-- +goose StatementEnd

-- A new table, sequence or function is closed to everyone but its owner;
-- each migration grants what is needed. The first two statements reverse
-- 00002. EXECUTE for PUBLIC is built in, and only a default without a
-- schema can take it away.
ALTER DEFAULT PRIVILEGES IN SCHEMA arb
    REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM arb_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA arb
    REVOKE USAGE ON SEQUENCES FROM arb_app;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

REVOKE ALL ON ALL TABLES IN SCHEMA arb FROM arb_app;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA arb FROM arb_app;

-- arb_app (the engine).
GRANT SELECT, INSERT, DELETE ON arb.signal_events, arb.signal_history_gaps TO arb_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.signal_episodes, arb.engine_sessions TO arb_app;
GRANT SELECT, INSERT, UPDATE ON arb.signal_consumer_offsets, arb.signal_partition_epochs TO arb_app;
GRANT USAGE ON SEQUENCE arb.signal_history_gaps_id_seq TO arb_app;
-- The engine creates a row with its first owner and never changes the owner.
-- It has no DELETE either: deleting and inserting a row would move it.
GRANT SELECT, INSERT (partition, owner, epoch),
    UPDATE (session, previous_session, epoch, updated_at) ON arb.partition_assignments TO arb_app;

-- arb_operator (partitionctl). recorded_by and recorded_at are not
-- insertable, so the audit always shows the login role and the real time.
GRANT USAGE ON SCHEMA arb TO arb_operator;
GRANT SELECT, UPDATE (owner, session, previous_session, epoch, updated_at)
    ON arb.partition_assignments TO arb_operator;
GRANT SELECT ON arb.engine_sessions TO arb_operator;
GRANT INSERT (partition, action, from_owner, to_owner, epoch, forced) ON arb.partition_handovers TO arb_operator;
GRANT USAGE ON SEQUENCE arb.partition_handovers_id_seq TO arb_operator;

-- arb_api (the API and accessctl). The grants on the Telegram and rule
-- tables are those 00007 gave arb_app.
GRANT USAGE ON SCHEMA arb TO arb_api;
GRANT SELECT ON arb.signal_events, arb.signal_episodes TO arb_api;
GRANT SELECT, INSERT, UPDATE ON arb.users, arb.user_settings TO arb_api;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.invitations, arb.sessions, arb.api_keys TO arb_api;
GRANT SELECT, INSERT, DELETE ON arb.grants TO arb_api;
GRANT SELECT, INSERT ON arb.access_audit TO arb_api;
GRANT SELECT, INSERT, DELETE ON arb.telegram_binding_tokens TO arb_api;
GRANT SELECT, UPDATE (state, updated_at) ON arb.telegram_bindings TO arb_api;
GRANT SELECT, UPDATE (channel_chat_id, updated_by, updated_at) ON arb.telegram_settings TO arb_api;
GRANT SELECT, INSERT (user_id, telegram_user_id) ON arb.channel_memberships TO arb_api;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.notify_rules TO arb_api;
GRANT SELECT ON arb.notify_deliveries TO arb_api;

-- Rights from 00007 that no query of the notifier uses.
REVOKE INSERT ON arb.channel_memberships FROM arb_notifier;
REVOKE DELETE ON arb.notify_consumer_offset, arb.notify_partition_epochs FROM arb_notifier;
REVOKE UPDATE ON arb.notify_stream_gaps FROM arb_notifier;

-- arb_notifier writes the audit only through this function, which runs with
-- the rights of its owner. The caller chooses one of the notifier's own
-- actions; the actor follows from the action, so it cannot blame a user for
-- anything else.
-- +goose StatementBegin
CREATE FUNCTION arb.record_notifier_audit(action text, target text, detail jsonb) RETURNS void
    LANGUAGE plpgsql
    SECURITY DEFINER
    -- Fixed, with the caller's temporary schema last: nothing the caller
    -- creates can take the place of a name used below.
    SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    actor uuid;
BEGIN
    -- The longest real detail holds an error of 200 bytes, at most 1200 when
    -- escaped; the limit keeps a taken-over notifier from filling the disk
    -- with a few calls.
    IF octet_length(detail::text) > 2048 THEN
        RAISE EXCEPTION 'notifier audit: detail too long' USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF action IN ('telegram.sender.halted', 'telegram.sender.resumed') AND target = 'telegram' THEN
        actor := NULL;
    ELSIF action = 'channel.member.untracked_removed' AND target ~ '^[0-9]{1,19}$' THEN
        actor := NULL; -- a Telegram account without a platform user
    ELSIF action IN ('telegram.bind', 'telegram.bind_refused', 'channel.member.add', 'channel.member.remove')
        AND pg_input_is_valid(target, 'uuid') THEN
        SELECT u.user_id INTO actor FROM arb.users u WHERE u.user_id = target::uuid;
        IF actor IS NULL THEN
            RAISE EXCEPTION 'notifier audit: unknown user' USING ERRCODE = 'insufficient_privilege';
        END IF;
        target := actor::text;
    ELSE
        RAISE EXCEPTION 'notifier audit: action or target not allowed' USING ERRCODE = 'insufficient_privilege';
    END IF;
    INSERT INTO arb.access_audit (actor_user_id, action, target, detail) VALUES (actor, action, target, detail);
END
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION arb.record_notifier_audit(text, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION arb.record_notifier_audit(text, text, jsonb) TO arb_notifier;
REVOKE INSERT ON arb.access_audit FROM arb_notifier;

-- +goose Down
-- Restores the rights as migrations 00002 to 00008 left them. The roles
-- stay: the operator removes each with DROP OWNED BY and DROP ROLE.
GRANT INSERT ON arb.access_audit, arb.channel_memberships TO arb_notifier;
GRANT DELETE ON arb.notify_consumer_offset, arb.notify_partition_epochs TO arb_notifier;
GRANT UPDATE ON arb.notify_stream_gaps TO arb_notifier;
DROP FUNCTION arb.record_notifier_audit(text, text, jsonb);

REVOKE ALL ON ALL TABLES IN SCHEMA arb FROM arb_app, arb_api, arb_operator;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA arb FROM arb_app, arb_api, arb_operator;
REVOKE USAGE ON SCHEMA arb FROM arb_api, arb_operator;

ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO PUBLIC;
ALTER DEFAULT PRIVILEGES IN SCHEMA arb
    GRANT USAGE ON SEQUENCES TO arb_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA arb
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO arb_app;

GRANT SELECT, INSERT, UPDATE, DELETE ON
    arb.signal_events, arb.signal_episodes, arb.signal_history_gaps, arb.signal_consumer_offsets,
    arb.signal_partition_epochs, arb.partition_assignments, arb.engine_sessions,
    arb.users, arb.invitations, arb.grants, arb.sessions, arb.api_keys, arb.user_settings TO arb_app;
GRANT SELECT, INSERT ON arb.access_audit, arb.partition_handovers TO arb_app;
GRANT USAGE ON SEQUENCE arb.signal_history_gaps_id_seq, arb.access_audit_audit_id_seq,
    arb.partition_handovers_id_seq TO arb_app;
GRANT SELECT, INSERT, DELETE ON arb.telegram_binding_tokens TO arb_app;
GRANT SELECT, UPDATE (state, updated_at) ON arb.telegram_bindings TO arb_app;
GRANT SELECT, UPDATE (channel_chat_id, updated_by, updated_at) ON arb.telegram_settings TO arb_app;
GRANT SELECT, INSERT (user_id, telegram_user_id) ON arb.channel_memberships TO arb_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.notify_rules TO arb_app;
GRANT SELECT ON arb.notify_deliveries TO arb_app;
