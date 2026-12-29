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

source qa/ports.sh
source qa/nats.sh
secret() { openssl rand -hex 16; }
take_ports QA_PG_PORT QA_REDIS_PORT QA_NATS_PORT
export QA_PG_ADMIN_PASSWORD=$(secret) QA_PG_MIGRATE_PASSWORD=$(secret) QA_PG_APP_PASSWORD=$(secret) QA_PG_API_PASSWORD=$(secret) QA_PG_NOTIFIER_PASSWORD=$(secret) QA_PG_OPERATOR_PASSWORD=$(secret)
project="arb-qa-access-$$"
compose=(docker compose -p "$project" -f qa/access/compose.yaml)

keys=$(mktemp -d)
cleanup() {
    local rc=$?
    nats_refused_only 0 "${compose[@]}" || rc=$((rc == 0 ? 1 : rc))
    "${compose[@]}" unpause postgres > /dev/null 2>&1 || true
    "${compose[@]}" down --volumes --rmi local --remove-orphans > /dev/null 2>&1 || rc=$((rc == 0 ? 1 : rc))
    rm -rf -- "$keys"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    exit "$rc"
}
trap cleanup EXIT
nats_keys "$keys"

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

dsn() { echo "postgres://$1:$2@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"; }
engine_dsn=$(dsn arb_app "$QA_PG_APP_PASSWORD")
api_dsn=$(dsn arb_api "$QA_PG_API_PASSWORD")
notifier_dsn=$(dsn arb_notifier "$QA_PG_NOTIFIER_PASSWORD")
admin_dsn=$(dsn arb "$QA_PG_ADMIN_PASSWORD")

echo "== database rights =="
# Every role connects and its rights are compared with db/privileges.md.
# This is the only gate that runs these tests, so none of them may skip.
ARB_TEST_ENGINE_DSN="$engine_dsn" \
ARB_TEST_API_DSN="$api_dsn" \
ARB_TEST_NOTIFIER_DSN="$notifier_dsn" \
ARB_TEST_OPERATOR_DSN=$(dsn arb_operator "$QA_PG_OPERATOR_PASSWORD") \
ARB_TEST_POSTGRES_ADMIN_DSN="$admin_dsn" \
    go test -race -count=1 -v ./db/ > "$report/rights-tests.log" 2>&1 ||
    { grep -v -- '--- PASS\|=== ' "$report/rights-tests.log"; exit 1; }
if grep -- '--- SKIP' "$report/rights-tests.log"; then
    echo "database rights tests skipped" >&2
    exit 1
fi
echo "PASS database rights ($(grep -c -- '--- PASS' "$report/rights-tests.log") checks)"

echo "== access integration tests =="
ARB_TEST_API_DSN="$api_dsn" go test -race -count=1 -v ./internal/access/ 2>&1 | tee "$report/integration-tests.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/integration-tests.log"; then
    echo "access integration tests skipped" >&2
    exit 1
fi
echo "PASS access integration tests"

echo "== notify API integration tests =="
# The notify endpoints as the real arb_api role, with arb_notifier playing
# the notifier's side: authorization, rule cap and versions, the channel
# change race, purges, and the plan of the per-user delivery list (EXPLAIN
# ANALYZE, recorded in the log; the admin role runs ANALYZE). They clear
# the notify tables, so they run alone; none of them may skip here.
ARB_TEST_API_DSN="$api_dsn" \
ARB_TEST_NOTIFIER_DSN="$notifier_dsn" \
ARB_TEST_POSTGRES_ADMIN_DSN="$admin_dsn" \
    go test -race -count=1 -v ./internal/notify/notifyapi/ 2>&1 | tee "$report/notifyapi-tests.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/notifyapi-tests.log"; then
    echo "notify API integration tests skipped" >&2
    exit 1
fi
echo "PASS notify API integration tests"

echo "== access scenarios =="
ENGINE_DSN="$engine_dsn" \
API_DSN="$api_dsn" \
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
