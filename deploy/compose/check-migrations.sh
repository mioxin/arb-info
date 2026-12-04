#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
project=arb-migration-$(basename "$ARB_LOCAL_ENV_DIR" | tr '[:upper:].' '[:lower:]-')
dc() { docker compose -p "$project" "$@"; }
query() { dc exec -T postgres psql -X -v ON_ERROR_STOP=1 -At -U arb -d arb -c "$1"; }
cleanup() {
    dc down --volumes --remove-orphans || echo 'Compose cleanup failed' >&2
    rm -- "$ARB_LOCAL_ENV_DIR/postgres.env" "$ARB_LOCAL_ENV_DIR/database.env" "$ARB_LOCAL_ENV_DIR/migrate.env" "$ARB_LOCAL_ENV_DIR/s3.env"
    rmdir -- "$ARB_LOCAL_ENV_DIR"
}
trap cleanup EXIT
dc up -d --wait --wait-timeout 120 postgres
test "$(query "SELECT to_regnamespace('arb') IS NULL AND to_regclass('public.goose_db_version') IS NULL")" = t
printf '%s\n' 'Empty database verified'
dc run --rm --no-deps migrate
state="SELECT oid::text || ':' || (SELECT count(*) FROM public.goose_db_version WHERE version_id = 1 AND is_applied) FROM pg_namespace WHERE nspname = 'arb'"
before=$(query "$state")
case "$before" in
    *:1) ;;
    *) echo "Unexpected baseline state: $before" >&2; exit 1 ;;
esac
dc stop postgres
dc up -d --wait --wait-timeout 120 postgres
dc run --rm --no-deps migrate
after=$(query "$state")
test "$before" = "$after"
printf 'Baseline namespace OID and applied migration count before/after restart: %s / %s\n' "$before" "$after"
