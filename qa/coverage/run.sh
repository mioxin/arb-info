#!/usr/bin/env bash
# Stage 8 acceptance: runs four synthetic market-data processes, two
# partitioned engines and two API replicas against a disposable NATS,
# PostgreSQL, Redis and object-store stack, and checks the coverage and
# handover scenarios with cmd/coverage-verify.
set -euo pipefail
cd "$(dirname "$0")/../.."

root=${COVERAGE_EVIDENCE:-.omo/evidence/qa-coverage}
mkdir -p "$root" build/qa-coverage
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
git rev-parse --verify HEAD > "$report/revision.txt"
git status --porcelain > "$report/worktree-status.txt"
cp qa/coverage/*.json "$report/"

source qa/ports.sh
source qa/nats.sh
secret() { openssl rand -hex 16; }
take_ports QA_PG_PORT QA_REDIS_PORT QA_NATS_PORT QA_S3_PORT
export QA_PG_ADMIN_PASSWORD=$(secret) QA_PG_MIGRATE_PASSWORD=$(secret) QA_PG_APP_PASSWORD=$(secret) QA_PG_API_PASSWORD=$(secret) QA_PG_NOTIFIER_PASSWORD=$(secret) QA_PG_OPERATOR_PASSWORD=$(secret) QA_PG_ENGINE_B_PASSWORD=$(secret)
export QA_S3_KEY=$(secret) QA_S3_SECRET=$(secret)
project="arb-qa-coverage-$$"
compose=(docker compose -p "$project" -f qa/coverage/compose.yaml)

keys=$(mktemp -d)
cleanup() {
    local rc=$?
    nats_refused_only 0 "${compose[@]}" || rc=$((rc == 0 ? 1 : rc))
    "${compose[@]}" logs --no-color > "$report/stack.log" 2>&1 || true
    "${compose[@]}" down --volumes --rmi local --remove-orphans > /dev/null 2>&1 || rc=$((rc == 0 ? 1 : rc))
    rm -rf -- "$keys"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    exit "$rc"
}
trap cleanup EXIT
nats_keys "$keys"

echo "== build =="
CGO_ENABLED=0 go build -trimpath -o build/qa-coverage/ \
    ./cmd/market-data ./cmd/arbitrage-engine ./cmd/api ./cmd/partitionctl ./cmd/coverage-verify
echo "PASS build"

echo "== stack ($project) =="
"${compose[@]}" up -d --wait --wait-timeout 180 postgres redis nats s3
"${compose[@]}" run --rm --no-deps provision-roles > "$report/provision-roles.log" 2>&1
"${compose[@]}" run --rm --no-deps migrate > "$report/migrate.log" 2>&1
echo "PASS stack"

pg="127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"
echo "== coverage scenarios =="
NATS_URL="nats://127.0.0.1:$QA_NATS_PORT" \
ENGINE_DSN="postgres://arb_app:$QA_PG_APP_PASSWORD@$pg" \
API_DSN="postgres://arb_api:$QA_PG_API_PASSWORD@$pg" \
OPERATOR_DSN="postgres://arb_operator:$QA_PG_OPERATOR_PASSWORD@$pg" \
ENGINE_B_POSTGRES_DSN="postgres://arb_engine_b:$QA_PG_ENGINE_B_PASSWORD@$pg" \
POSTGRES_ADMIN_DSN="postgres://arb:$QA_PG_ADMIN_PASSWORD@$pg" \
REDIS_URL="redis://127.0.0.1:$QA_REDIS_PORT/0" \
ARCHIVE_S3_ENDPOINT="http://127.0.0.1:$QA_S3_PORT" \
ARCHIVE_S3_BUCKET=arb-archive \
AWS_REGION=us-east-1 \
AWS_ACCESS_KEY_ID="$QA_S3_KEY" \
AWS_SECRET_ACCESS_KEY="$QA_S3_SECRET" \
MARKET_DATA_BIN=build/qa-coverage/market-data \
ENGINE_BIN=build/qa-coverage/arbitrage-engine \
API_BIN=build/qa-coverage/api \
PARTITIONCTL_BIN=build/qa-coverage/partitionctl \
COVERAGE_DIR=qa/coverage \
QA_COMPOSE="${compose[*]}" \
EVIDENCE_DIR="$report" \
    build/qa-coverage/coverage-verify 2>&1 | tee "$report/verify.log" || status=$?
echo "evidence: $report"
exit "${status:-0}"
