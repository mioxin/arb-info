#!/usr/bin/env bash
# Stage 9 acceptance: runs the real engine, two API replicas and accessctl
# against a disposable PostgreSQL, Redis and NATS stack and checks the
# access scenarios with cmd/access-verify.
set -euo pipefail
cd "$(dirname "$0")/../.."

root=${ACCESS_EVIDENCE:-.omo/evidence/qa-access}
mkdir -p "$root" build/qa-access
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
git rev-parse --verify HEAD > "$report/revision.txt"
git status --porcelain > "$report/worktree-status.txt"
cp deploy/topology/demo.json "$report/topology.json"

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'; }
secret() { openssl rand -hex 16; }
export QA_PG_PORT=$(free_port) QA_REDIS_PORT=$(free_port) QA_NATS_PORT=$(free_port)
export QA_PG_ADMIN_PASSWORD=$(secret) QA_PG_MIGRATE_PASSWORD=$(secret) QA_PG_APP_PASSWORD=$(secret) QA_PG_NOTIFIER_PASSWORD=$(secret)
project="arb-qa-access-$$"
compose=(docker compose -p "$project" -f qa/access/compose.yaml)

cleanup() {
    local rc=$?
    "${compose[@]}" unpause postgres > /dev/null 2>&1 || true
    "${compose[@]}" down --volumes --rmi local --remove-orphans > /dev/null 2>&1 || rc=$((rc == 0 ? 1 : rc))
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    exit "$rc"
}
trap cleanup EXIT

echo "== build =="
CGO_ENABLED=0 go build -trimpath -o build/qa-access/ ./cmd/arbitrage-engine ./cmd/api ./cmd/accessctl ./cmd/access-verify
echo "PASS build"

echo "== Argon2id cost =="
# The measured cost of one password hash at the production parameters.
go test -run '^$' -bench Argon2Default -benchtime 10x ./internal/access/ 2>&1 | tee "$report/argon2-benchmark.txt"
test "${PIPESTATUS[0]}" -eq 0
echo "PASS Argon2id cost"

echo "== stack ($project) =="
"${compose[@]}" up -d --wait --wait-timeout 180 postgres redis nats
"${compose[@]}" run --rm --no-deps provision-roles > "$report/provision-roles.log" 2>&1
"${compose[@]}" run --rm --no-deps migrate > "$report/migrate.log" 2>&1
echo "PASS stack"

app_dsn="postgres://arb_app:$QA_PG_APP_PASSWORD@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"
admin_dsn="postgres://arb:$QA_PG_ADMIN_PASSWORD@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"

echo "== access integration tests =="
ARB_TEST_POSTGRES_DSN="$app_dsn" go test -race -count=1 ./internal/access/ 2>&1 | tee "$report/integration-tests.log"
test "${PIPESTATUS[0]}" -eq 0
echo "PASS access integration tests"

echo "== notify API integration tests =="
# The notify endpoints as the real arb_app role, with arb_notifier playing
# the notifier's side: authorization, rule cap and versions, the channel
# change race, purges, and the plan of the per-user delivery list (EXPLAIN
# ANALYZE, recorded in the log; the admin role runs ANALYZE). They clear
# the notify tables, so they run alone; none of them may skip here.
ARB_TEST_POSTGRES_DSN="$app_dsn" \
ARB_TEST_NOTIFIER_DSN="postgres://arb_notifier:$QA_PG_NOTIFIER_PASSWORD@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable" \
ARB_TEST_POSTGRES_ADMIN_DSN="$admin_dsn" \
    go test -race -count=1 -v ./internal/notify/notifyapi/ 2>&1 | tee "$report/notifyapi-tests.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/notifyapi-tests.log"; then
    echo "notify API integration tests skipped" >&2
    exit 1
fi
echo "PASS notify API integration tests"

echo "== access scenarios =="
POSTGRES_DSN="$app_dsn" \
POSTGRES_ADMIN_DSN="$admin_dsn" \
NATS_URL="nats://127.0.0.1:$QA_NATS_PORT" \
REDIS_URL="redis://127.0.0.1:$QA_REDIS_PORT/0" \
ENGINE_BIN=build/qa-access/arbitrage-engine \
API_BIN=build/qa-access/api \
ACCESSCTL_BIN=build/qa-access/accessctl \
TOPOLOGY_FILE=deploy/topology/demo.json \
QA_COMPOSE="${compose[*]}" \
EVIDENCE_DIR="$report" \
    build/qa-access/access-verify 2>&1 | tee "$report/verify.log"
status=${PIPESTATUS[0]}
echo "evidence: $report"
exit "$status"
