#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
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
            "$ARB_LOCAL_ENV_DIR/migrate.env" "$ARB_LOCAL_ENV_DIR/s3.env" &&
            rmdir -- "$ARB_LOCAL_ENV_DIR" || cleanup_status=$?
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
dc run --rm --no-deps migrate
# Every numbered migration file must be applied, in order.
expected_versions=$(for f in migrations/[0-9]*.sql; do basename "$f" | sed 's/_.*//; s/^0*//'; done | paste -sd, -)
test "$(query "SELECT string_agg(version_id::text, ',' ORDER BY version_id)
    FROM public.goose_db_version WHERE version_id > 0 AND is_applied")" = "$expected_versions"
# The newest migration must roll back and re-apply cleanly, also over
# existing application rows.
query "INSERT INTO arb.signal_episodes (episode_id, partition, last_revision, expires_at_ms)
    VALUES ('migration-probe', 'probe', 1, 1)" >/dev/null
dc run --rm --no-deps migrate down
dc run --rm --no-deps migrate up
test "$(query "SELECT count(*) FROM arb.signal_episodes WHERE episode_id = 'migration-probe'")" = 1
query "DELETE FROM arb.signal_episodes WHERE episode_id = 'migration-probe'" >/dev/null
test "$(query "SELECT string_agg(version_id::text, ',' ORDER BY version_id)
    FROM (SELECT DISTINCT ON (version_id) version_id, is_applied FROM public.goose_db_version
          WHERE version_id > 0 ORDER BY version_id, id DESC) v WHERE is_applied")" = "$expected_versions"
printf '%s\n' 'Newest migration rolled back and re-applied'
login arb_migrate <<'SQL'
CREATE TABLE arb.persistence_probe (id serial PRIMARY KEY, marker text NOT NULL);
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
