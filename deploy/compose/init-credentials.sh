#!/bin/sh
set -eu
umask 077
bootstrap_password=$(openssl rand -hex 32)
migrate_password=$(openssl rand -hex 32)
app_password=$(openssl rand -hex 32)
api_password=$(openssl rand -hex 32)
notifier_password=$(openssl rand -hex 32)
operator_password=$(openssl rand -hex 32)
access=$(openssl rand -hex 16)
secret=$(openssl rand -hex 32)
credentials=$(mktemp -d /tmp/arb-local.XXXXXXXX)
{
    printf 'POSTGRES_PASSWORD=%s\nPOSTGRES_MIGRATE_PASSWORD=%s\n' "$bootstrap_password" "$migrate_password"
    printf 'POSTGRES_APP_PASSWORD=%s\nPOSTGRES_API_PASSWORD=%s\n' "$app_password" "$api_password"
    printf 'POSTGRES_NOTIFIER_PASSWORD=%s\nPOSTGRES_OPERATOR_PASSWORD=%s\n' "$notifier_password" "$operator_password"
} > "$credentials/postgres.env"
# One login per service (db/privileges.md): database.env is the engine's, and
# operator.env is for partitionctl in the operator's shell, never for a service.
dsn() { printf 'POSTGRES_DSN=postgres://%s:%s@postgres:5432/arb?sslmode=disable\n' "$1" "$2"; }
dsn arb_app "$app_password" > "$credentials/database.env"
dsn arb_api "$api_password" > "$credentials/api.env"
dsn arb_notifier "$notifier_password" > "$credentials/notifier.env"
dsn arb_operator "$operator_password" > "$credentials/operator.env"
printf 'GOOSE_DBSTRING=postgres://arb_migrate:%s@postgres:5432/arb?sslmode=disable\n' "$migrate_password" > "$credentials/migrate.env"
printf 'AWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n' "$access" "$secret" > "$credentials/s3.env"
# Nobody receives alerts at this address: the operator replaces it.
{
    printf 'GF_SECURITY_ADMIN_PASSWORD=%s\n' "$(openssl rand -hex 32)"
    printf 'ALERT_WEBHOOK_URL=http://alert-receiver.invalid/\n'
} > "$credentials/grafana.env"
# The API key of the probe, which exists only after the first login. Another
# user reads it in the container; the directory above keeps others out.
mkdir -m 0755 "$credentials/probe"
: > "$credentials/probe/api-key"
chmod 0644 "$credentials/probe/api-key"
"$(dirname "$0")/../nats/create-keys.sh" "$credentials"
printf '%s\n' "$credentials"
