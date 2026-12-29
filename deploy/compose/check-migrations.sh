#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
export COMPOSE_FILE=compose.yaml:deploy/compose/check-migrations.yaml
project=arb-migration-$(basename "$ARB_LOCAL_ENV_DIR" | tr '[:upper:].' '[:lower:]-')
dc() { docker compose -p "$project" "$@"; }
query() { dc exec -T postgres psql -X -v ON_ERROR_STOP=1 -At -U arb -d arb -c "$1"; }
login() {
    dc exec -T postgres sh -ec '
        case "$1" in
            arb_migrate) PGPASSWORD=$POSTGRES_MIGRATE_PASSWORD ;;
            arb_app) PGPASSWORD=$POSTGRES_APP_PASSWORD ;;
            *) exit 2 ;;
        esac
        export PGPASSWORD
        exec psql -X -v ON_ERROR_STOP=1 -h 127.0.0.1 -U "$1" -d arb
    ' sh "$1"
}
cleanup() {
    primary_status=$?
    trap - EXIT
    trap '' INT TERM
    cleanup_status=0
    if dc down --volumes --rmi local --remove-orphans; then
        rm -- "$ARB_LOCAL_ENV_DIR/postgres.env" "$ARB_LOCAL_ENV_DIR/database.env" \
            "$ARB_LOCAL_ENV_DIR/api.env" "$ARB_LOCAL_ENV_DIR/notifier.env" \
            "$ARB_LOCAL_ENV_DIR/operator.env" "$ARB_LOCAL_ENV_DIR/migrate.env" \
            "$ARB_LOCAL_ENV_DIR/s3.env" "$ARB_LOCAL_ENV_DIR/grafana.env" \
            "$ARB_LOCAL_ENV_DIR"/nats-*.env "$ARB_LOCAL_ENV_DIR/nats-operator.seed" "$ARB_LOCAL_ENV_DIR/nats-users.conf" \
            "$ARB_LOCAL_ENV_DIR/probe/api-key" &&
            rmdir -- "$ARB_LOCAL_ENV_DIR/probe" "$ARB_LOCAL_ENV_DIR" || cleanup_status=$?
        if [ "$cleanup_status" -ne 0 ]; then
            printf 'Credential removal failed for project %s (%s, exit %s)\n' \
                "$project" "$ARB_LOCAL_ENV_DIR" "$cleanup_status" >&2
        fi
    else
        cleanup_status=$?
        printf 'Compose cleanup failed for project %s (exit %s); credentials retained: %s\n' \
            "$project" "$cleanup_status" "$ARB_LOCAL_ENV_DIR" >&2
    fi
    if [ "$primary_status" -ne 0 ]; then
        exit "$primary_status"
    fi
    exit "$cleanup_status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
printf 'Migration check Compose project: %s\n' "$project"
dc up -d --wait --wait-timeout 120 postgres
test "$(query "SELECT to_regnamespace('arb') IS NULL AND to_regclass('public.goose_db_version') IS NULL")" = t
printf '%s\n' 'Empty database verified'

# rights prints every right in the schema, one per line: on the schema, its
# tables, columns, sequences and functions, and the default privileges. An
# object without an ACL has the built-in one, which acldefault spells out.
rights() {
    query "SELECT * FROM (
        SELECT 'schema', a::text FROM pg_namespace n,
            aclexplode(coalesce(n.nspacl, acldefault('n', n.nspowner))) a WHERE n.nspname = 'arb'
        UNION ALL
        SELECT c.relname, a::text FROM pg_class c,
            aclexplode(coalesce(c.relacl, acldefault(CASE c.relkind WHEN 'S' THEN 's' ELSE 'r' END::\"char\", c.relowner))) a
            WHERE c.relnamespace = 'arb'::regnamespace AND c.relkind IN ('r', 'S')
        UNION ALL
        SELECT format('%s.%s', t.attrelid::regclass, t.attname), a::text
            FROM pg_attribute t JOIN pg_class c ON c.oid = t.attrelid, aclexplode(t.attacl) a
            WHERE c.relnamespace = 'arb'::regnamespace
        UNION ALL
        SELECT p.oid::regprocedure::text, a::text FROM pg_proc p,
            aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a WHERE p.pronamespace = 'arb'::regnamespace
        UNION ALL
        SELECT format('default %s %s', d.defaclnamespace, d.defaclobjtype), a::text
            FROM pg_default_acl d, aclexplode(d.defaclacl) a
    ) r (object, acl) ORDER BY object, acl"
}
# refused STEP MESSAGE: the migration must stop with its instruction.
refused() {
    if output=$(dc run --rm --no-deps migrate up 2>&1); then
        printf 'Migration %s applied without its roles\n' "$1" >&2
        exit 1
    fi
    printf '%s\n' "$output" | grep -qF "$2 role missing: run deploy/compose/provision-roles.sql as superuser before migrating"
}

# Upgrade of a pre-stage-10 database.
dc run --rm --no-deps migrate up-to 6
query "INSERT INTO arb.users (username, password_hash, role) VALUES ('upgrade-probe', 'x', 'member')" >/dev/null
query "INSERT INTO arb.signal_episodes (episode_id, partition, last_revision, expires_at_ms)
    VALUES ('upgrade-probe', 'probe', 1, 1)" >/dev/null
refused 7 arb_notifier
test "$(query "SELECT to_regclass('arb.notify_deliveries') IS NULL")" = t
printf '%s\n' 'Migration without provisioning refused with the instruction'
for name in POSTGRES_API_PASSWORD POSTGRES_NOTIFIER_PASSWORD POSTGRES_OPERATOR_PASSWORD; do
    if output=$(dc run --rm --no-deps -e "$name=" provision-roles 2>&1); then
        printf 'Provisioning succeeded without %s\n' "$name" >&2
        exit 1
    fi
    printf '%s\n' "$output" | grep -qF "$name is not set"
done
roles="'arb_api', 'arb_notifier', 'arb_operator'"
test "$(query "SELECT count(*) FROM pg_roles WHERE rolname IN ($roles)")" = 0
service_roles="SELECT r.rolname, r.rolcanlogin, r.rolconfig, d.datacl
    FROM pg_roles r, pg_database d WHERE r.rolname IN ($roles) AND d.datname = 'arb' ORDER BY 1"
dc run --rm --no-deps provision-roles
provisioned=$(query "$service_roles")
test "$(printf '%s\n' "$provisioned" | wc -l)" = 3
dc run --rm --no-deps provision-roles
test "$(query "$service_roles")" = "$provisioned"
test "$(query "SELECT rolconfig FROM pg_roles WHERE rolname = 'arb_notifier'")" = \
    '{idle_in_transaction_session_timeout=5s,statement_timeout=5s}'
printf '%s\n' 'Provisioning is idempotent and sets the arb_notifier session timeouts'
# Upgrade of a database at migration 8, which has no roles for the API and
# the operator yet.
dc run --rm --no-deps migrate up-to 8
rights_8=$(rights)
query "DROP OWNED BY arb_api, arb_operator; DROP ROLE arb_api, arb_operator" >/dev/null
refused 9 'arb_api or arb_operator'
test "$(rights)" = "$rights_8"
dc run --rm --no-deps provision-roles
dc run --rm --no-deps migrate up
rights_9=$(rights)
test "$rights_9" != "$rights_8"
test "$(query "SELECT count(*) FROM arb.users WHERE username = 'upgrade-probe'")" = 1
test "$(query "SELECT count(*) FROM arb.signal_episodes WHERE episode_id = 'upgrade-probe'")" = 1
query "DELETE FROM arb.signal_episodes WHERE episode_id = 'upgrade-probe'" >/dev/null
query "DELETE FROM arb.users WHERE username = 'upgrade-probe'" >/dev/null
server_log=$(dc logs --no-color postgres 2>&1)
# Positive control: the statement log was on when the image created the
# database, just before roles.sql, and when the probe rows were written.
printf '%s\n' "$server_log" | grep -qF 'CREATE DATABASE "arb"'
printf '%s\n' "$server_log" | grep -qF "VALUES ('upgrade-probe'"
passwords=0
while IFS='=' read -r name password; do
    test -n "$password"
    if printf '%s\n' "$server_log" | grep -qF "$password"; then
        printf '%s reached the PostgreSQL log\n' "$name" >&2
        exit 1
    fi
    passwords=$((passwords + 1))
done < "$ARB_LOCAL_ENV_DIR/postgres.env"
test "$passwords" = 6
printf '%s\n' 'Upgrade from migrations 6 and 8 verified; no password in the statement log'
# Every numbered migration file must be applied, in order.
expected_versions=$(for f in migrations/[0-9]*.sql; do basename "$f" | sed 's/_.*//; s/^0*//'; done | paste -sd, -)
test "$(query "SELECT string_agg(version_id::text, ',' ORDER BY version_id)
    FROM public.goose_db_version WHERE version_id > 0 AND is_applied")" = "$expected_versions"
# The migrations from stage 10 on (7 onwards) must roll back and re-apply cleanly,
# also over existing application rows.
query "INSERT INTO arb.signal_episodes (episode_id, partition, last_revision, expires_at_ms)
    VALUES ('migration-probe', 'probe', 1, 1)" >/dev/null
dc run --rm --no-deps migrate down-to 8
if [ "$(rights)" != "$rights_8" ]; then
    printf '%s\n' 'Rolling back migration 9 did not restore the earlier rights' >&2
    exit 1
fi
printf '%s\n' 'Rolling back migration 9 restored the rights of migration 8 exactly'
dc run --rm --no-deps migrate down-to 6
# The down migrations themselves must revoke every grant they made on the
# schema, its tables and their columns; DROP OWNED below would hide a
# missing one.
test "$(query "SELECT (SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a
        WHERE a.grantee::regrole::text IN ($roles))
    + (SELECT count(*) FROM pg_attribute t, aclexplode(t.attacl) a
        WHERE a.grantee::regrole::text IN ($roles))
    + (SELECT count(*) FROM pg_namespace n, aclexplode(n.nspacl) a
        WHERE a.grantee::regrole::text IN ($roles))")" = 0
printf '%s\n' 'Rolling back migration 7 left no grants of the service roles'
# Then the operator can remove the roles.
query "DROP OWNED BY arb_api, arb_notifier, arb_operator; DROP ROLE arb_api, arb_notifier, arb_operator" >/dev/null
test "$(query "SELECT count(*) FROM pg_roles WHERE rolname IN ($roles)")" = 0
dc run --rm --no-deps provision-roles
dc run --rm --no-deps migrate up
test "$(query "SELECT count(*) FROM arb.signal_episodes WHERE episode_id = 'migration-probe'")" = 1
query "DELETE FROM arb.signal_episodes WHERE episode_id = 'migration-probe'" >/dev/null
test "$(query "SELECT string_agg(version_id::text, ',' ORDER BY version_id)
    FROM (SELECT DISTINCT ON (version_id) version_id, is_applied FROM public.goose_db_version
          WHERE version_id > 0 ORDER BY version_id, id DESC) v WHERE is_applied")" = "$expected_versions"
printf '%s\n' 'Migrations from stage 10 on rolled back and re-applied'
# A new table is closed until its migration grants rights.
login arb_migrate <<'SQL'
CREATE TABLE arb.persistence_probe (id serial PRIMARY KEY, marker text NOT NULL);
GRANT SELECT, INSERT, UPDATE, DELETE ON arb.persistence_probe TO arb_app;
GRANT USAGE ON SEQUENCE arb.persistence_probe_id_seq TO arb_app;
SQL
login arb_app <<'SQL'
INSERT INTO arb.persistence_probe (marker) VALUES ('initial'), ('discard');
UPDATE arb.persistence_probe SET marker = 'persisted' WHERE marker = 'initial';
DELETE FROM arb.persistence_probe WHERE marker = 'discard';
DO $$
DECLARE
    statement text;
BEGIN
    IF (SELECT array_agg(marker ORDER BY id) FROM arb.persistence_probe)
        IS DISTINCT FROM ARRAY['persisted'] THEN
        RAISE EXCEPTION 'Application DML did not leave the expected marker';
    END IF;
    FOREACH statement IN ARRAY ARRAY[
        'ALTER SCHEMA arb RENAME TO arb_changed',
        'CREATE TABLE arb.forbidden (id integer)',
        'CREATE TABLE public.forbidden (id integer)',
        'CREATE TEMP TABLE forbidden (id integer)',
        'INSERT INTO public.goose_db_version (version_id, is_applied) VALUES (999, true)',
        'UPDATE public.goose_db_version SET is_applied = false WHERE version_id = 1',
        'DELETE FROM public.goose_db_version WHERE version_id = 1'
    ] LOOP
        BEGIN
            EXECUTE statement;
            RAISE EXCEPTION 'Application unexpectedly allowed: %', statement;
        EXCEPTION WHEN insufficient_privilege THEN
            NULL;
        END;
    END LOOP;
END;
$$;
SQL
printf '%s\n' 'Application DML and schema/ledger denials verified'

state="SELECT n.oid,
    (SELECT jsonb_agg(to_jsonb(v) ORDER BY v.id) FROM public.goose_db_version v),
    (SELECT marker FROM arb.persistence_probe)
    FROM pg_namespace n WHERE n.nspname = 'arb'"
before=$(query "$state")
old_container=$(dc ps -q postgres)
dc up -d --wait --wait-timeout 120 --force-recreate postgres
new_container=$(dc ps -q postgres)
if [ -z "$old_container" ] || [ -z "$new_container" ] || [ "$old_container" = "$new_container" ]; then
    printf 'Expected a different PostgreSQL container; before=%s after=%s\n' \
        "$old_container" "$new_container" >&2
    exit 1
fi
restored=$(query "$state")
if [ "$before" != "$restored" ]; then
    printf '%s\n' 'Schema, Goose ledger, or application data changed before Goose reran' >&2
    exit 1
fi
printf 'Schema, Goose ledger, and application data survived container replacement: %s -> %s\n' \
    "$old_container" "$new_container"
dc run --rm --no-deps migrate
after=$(query "$state")
test "$before" = "$after"
printf '%s\n' 'Goose rerun left the schema, ledger, and application data unchanged'
