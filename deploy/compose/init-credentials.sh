#!/bin/sh
set -eu
umask 077
credentials=$(mktemp -d /tmp/arb-local.XXXXXXXX)
password=$(openssl rand -hex 32)
access=$(openssl rand -hex 16)
secret=$(openssl rand -hex 32)
printf 'POSTGRES_PASSWORD=%s\n' "$password" > "$credentials/postgres.env"
printf 'POSTGRES_DSN=postgres://arb:%s@postgres:5432/arb?sslmode=disable\n' "$password" > "$credentials/database.env"
printf 'GOOSE_DBSTRING=postgres://arb:%s@postgres:5432/arb?sslmode=disable\n' "$password" > "$credentials/migrate.env"
printf 'AWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n' "$access" "$secret" > "$credentials/s3.env"
printf '%s\n' "$credentials"
