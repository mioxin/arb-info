#!/bin/sh
set -eu
umask 077
bootstrap_password=$(openssl rand -hex 32)
migrate_password=$(openssl rand -hex 32)
app_password=$(openssl rand -hex 32)
notifier_password=$(openssl rand -hex 32)
access=$(openssl rand -hex 16)
secret=$(openssl rand -hex 32)
credentials=$(mktemp -d /tmp/arb-local.XXXXXXXX)
printf 'POSTGRES_PASSWORD=%s\nPOSTGRES_MIGRATE_PASSWORD=%s\nPOSTGRES_APP_PASSWORD=%s\nPOSTGRES_NOTIFIER_PASSWORD=%s\n' \
    "$bootstrap_password" "$migrate_password" "$app_password" "$notifier_password" > "$credentials/postgres.env"
printf 'POSTGRES_DSN=postgres://arb_app:%s@postgres:5432/arb?sslmode=disable\n' "$app_password" > "$credentials/database.env"
printf 'POSTGRES_DSN=postgres://arb_notifier:%s@postgres:5432/arb?sslmode=disable\n' "$notifier_password" > "$credentials/notifier.env"
printf 'GOOSE_DBSTRING=postgres://arb_migrate:%s@postgres:5432/arb?sslmode=disable\n' "$migrate_password" > "$credentials/migrate.env"
printf 'AWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n' "$access" "$secret" > "$credentials/s3.env"
printf '%s\n' "$credentials"
