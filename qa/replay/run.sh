#!/usr/bin/env bash
# Stage 7 acceptance: runs the real market-data (synthetic feeds, short
# segments, control data) and arbitrage-engine binaries against a
# disposable NATS, SeaweedFS S3, VictoriaMetrics, PostgreSQL and Redis
# stack, then checks the replay scenarios with cmd/replay-verify.
set -euo pipefail
cd "$(dirname "$0")/../.."

root=${REPLAY_EVIDENCE:-.omo/evidence/qa-replay}
mkdir -p "$root" build/qa-replay
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
git rev-parse --verify HEAD > "$report/revision.txt"
git status --porcelain > "$report/worktree-status.txt"
cp qa/replay/feeds.json "$report/feeds.json"

source qa/ports.sh
source qa/nats.sh
secret() { openssl rand -hex 16; }
take_ports QA_PG_PORT QA_REDIS_PORT QA_NATS_PORT QA_S3_PORT QA_VM_PORT
export QA_PG_ADMIN_PASSWORD=$(secret) QA_PG_MIGRATE_PASSWORD=$(secret) QA_PG_APP_PASSWORD=$(secret) QA_PG_API_PASSWORD=$(secret) QA_PG_NOTIFIER_PASSWORD=$(secret) QA_PG_OPERATOR_PASSWORD=$(secret)
export QA_S3_KEY=$(secret) QA_S3_SECRET=$(secret)
project="arb-qa-replay-$$"
compose=(docker compose -p "$project" -f qa/replay/compose.yaml)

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
CGO_ENABLED=0 go build -trimpath -o build/qa-replay/ ./cmd/market-data ./cmd/arbitrage-engine ./cmd/replay-verify
echo "PASS build"

echo "== stack ($project) =="
"${compose[@]}" up -d --wait --wait-timeout 180 postgres redis nats s3 victoriametrics
"${compose[@]}" run --rm --no-deps provision-roles > "$report/provision-roles.log" 2>&1
"${compose[@]}" run --rm --no-deps migrate > "$report/migrate.log" 2>&1
echo "PASS stack"

echo "== replay scenarios =="
NATS_URL="nats://127.0.0.1:$QA_NATS_PORT" \
POSTGRES_DSN="postgres://arb_app:$QA_PG_APP_PASSWORD@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable" \
REDIS_URL="redis://127.0.0.1:$QA_REDIS_PORT/0" \
ARCHIVE_S3_ENDPOINT="http://127.0.0.1:$QA_S3_PORT" \
ARCHIVE_S3_BUCKET=arb-archive \
AWS_REGION=us-east-1 \
AWS_ACCESS_KEY_ID="$QA_S3_KEY" \
AWS_SECRET_ACCESS_KEY="$QA_S3_SECRET" \
METRICS_URL="http://127.0.0.1:$QA_VM_PORT" \
MARKET_DATA_BIN=build/qa-replay/market-data \
ENGINE_BIN=build/qa-replay/arbitrage-engine \
MARKET_FEEDS=qa/replay/feeds.json \
TOPOLOGY_FILE=deploy/topology/demo.json \
QA_COMPOSE="${compose[*]}" \
EVIDENCE_DIR="$report" \
    build/qa-replay/replay-verify 2>&1 | tee "$report/verify.log" || status=$?
echo "evidence: $report"
exit "${status:-0}"
