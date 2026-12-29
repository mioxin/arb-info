#!/usr/bin/env bash
# Stage 6 acceptance: runs the real engine and API binaries against a
# disposable NATS, PostgreSQL and volatile Redis stack and checks the
# lifecycle scenarios with cmd/lifecycle-verify.
set -euo pipefail
cd "$(dirname "$0")/../.."

root=${LIFECYCLE_EVIDENCE:-.omo/evidence/qa-lifecycle}
mkdir -p "$root" build/qa-lifecycle
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
git rev-parse --verify HEAD > "$report/revision.txt"
cp deploy/topology/demo.json "$report/topology.json"

source qa/ports.sh
source qa/nats.sh
secret() { openssl rand -hex 16; }
take_ports QA_PG_PORT QA_REDIS_PORT QA_NATS_PORT
export QA_PG_ADMIN_PASSWORD=$(secret) QA_PG_MIGRATE_PASSWORD=$(secret) QA_PG_APP_PASSWORD=$(secret) QA_PG_API_PASSWORD=$(secret) QA_PG_NOTIFIER_PASSWORD=$(secret) QA_PG_OPERATOR_PASSWORD=$(secret)
project="arb-qa-lifecycle-$$"
compose=(docker compose -p "$project" -f qa/lifecycle/compose.yaml)

keys=$(mktemp -d)
refused_on_purpose=0
cleanup() {
    local rc=$?
    nats_refused_only "$refused_on_purpose" "${compose[@]}" || rc=$((rc == 0 ? 1 : rc))
    "${compose[@]}" logs --no-color > "$report/stack.log" 2>&1 || true
    "${compose[@]}" down --volumes --rmi local --remove-orphans > /dev/null 2>&1 || rc=$((rc == 0 ? 1 : rc))
    rm -rf -- "$keys"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    exit "$rc"
}
trap cleanup EXIT
nats_keys "$keys"

echo "== build =="
CGO_ENABLED=0 go build -trimpath -o build/qa-lifecycle/ ./cmd/arbitrage-engine ./cmd/api ./cmd/lifecycle-verify
echo "PASS build"

echo "== stack ($project) =="
"${compose[@]}" up -d --wait --wait-timeout 180 postgres redis nats
"${compose[@]}" run --rm --no-deps provision-roles > "$report/provision-roles.log" 2>&1
"${compose[@]}" run --rm --no-deps migrate > "$report/migrate.log" 2>&1
echo "PASS stack"

dsn() { echo "postgres://$1:$2@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"; }
engine_dsn=$(dsn arb_app "$QA_PG_APP_PASSWORD")
api_dsn=$(dsn arb_api "$QA_PG_API_PASSWORD")
admin_dsn=$(dsn arb "$QA_PG_ADMIN_PASSWORD")
redis_url="redis://127.0.0.1:$QA_REDIS_PORT/0"

echo "== NATS permissions =="
# Every user of deploy/nats/nats.conf against the subjects of the others. The
# server must have logged the refusals, or the check of its log in cleanup
# would find nothing in any suite.
NATS_URL="nats://127.0.0.1:$QA_NATS_PORT" \
    go test -race -count=1 -v -run TestPermissions ./internal/qaproc/ 2>&1 | tee "$report/nats-permissions.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/nats-permissions.log" || ! grep -q -- '--- PASS: TestPermissions' "$report/nats-permissions.log"; then
    echo "NATS permission tests skipped" >&2
    exit 1
fi
refused_on_purpose=$(nats_refusals "${compose[@]}")
((refused_on_purpose > 0)) || { echo "the refusals are not in the log of NATS" >&2; exit 1; }
echo "PASS NATS permissions ($refused_on_purpose refusals)"

echo "== store integration tests =="
# They truncate the signal tables and flush Redis, so they run before the
# scenarios on the same disposable stack. None may skip here.
ARB_TEST_ENGINE_DSN="$engine_dsn" \
ARB_TEST_OPERATOR_DSN=$(dsn arb_operator "$QA_PG_OPERATOR_PASSWORD") \
ARB_TEST_POSTGRES_ADMIN_DSN="$admin_dsn" \
ARB_TEST_REDIS_URL="$redis_url" \
    go test -race -count=1 -v ./internal/history/ ./internal/projection/ ./internal/partition/ 2>&1 | tee "$report/integration-tests.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/integration-tests.log"; then
    echo "store integration tests skipped" >&2
    exit 1
fi
echo "PASS store integration tests"

echo "== history read integration tests =="
# GET /v1/history paging under concurrent inserts and the rare-view plan
# check (EXPLAIN ANALYZE, recorded in the log). They add and delete their
# own rows as the admin role, because the API only reads them. None may skip.
ARB_TEST_API_DSN="$api_dsn" \
ARB_TEST_POSTGRES_ADMIN_DSN="$admin_dsn" \
    go test -race -count=1 -v ./internal/api/ 2>&1 | tee "$report/history-tests.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/history-tests.log"; then
    echo "history read integration tests skipped" >&2
    exit 1
fi
echo "PASS history read integration tests"

echo "== notifier integration tests =="
# The notifier's fenced consumer, outbox, leader election
# (including SIGSTOP failover of real processes) and durable replay. They
# clear the notifier tables and remove the SIGNALS stream when done, so the
# scenarios below start from a clean stream; none of them may skip here.
# notifyapi's tests clear the same tables and go test runs packages in
# parallel, so they have their own step in qa/access/run.sh.
mapfile -t notifier_packages < <(go list ./internal/notify/... | grep -v '/notifyapi$')
ARB_TEST_API_DSN="$api_dsn" \
ARB_TEST_NOTIFIER_DSN=$(dsn arb_notifier "$QA_PG_NOTIFIER_PASSWORD") \
ARB_TEST_POSTGRES_ADMIN_DSN="$admin_dsn" \
NATS_URL="nats://127.0.0.1:$QA_NATS_PORT" \
    go test -race -count=1 -v "${notifier_packages[@]}" 2>&1 | tee "$report/notifier-tests.log"
test "${PIPESTATUS[0]}" -eq 0
if grep -q -- '--- SKIP' "$report/notifier-tests.log"; then
    echo "notifier integration tests skipped" >&2
    exit 1
fi
echo "PASS notifier integration tests"

echo "== lifecycle scenarios =="
NATS_URL="nats://127.0.0.1:$QA_NATS_PORT" \
ENGINE_DSN="$engine_dsn" \
API_DSN="$api_dsn" \
REDIS_URL="$redis_url" \
ENGINE_BIN=build/qa-lifecycle/arbitrage-engine \
API_BIN=build/qa-lifecycle/api \
TOPOLOGY_FILE=deploy/topology/demo.json \
QA_COMPOSE="${compose[*]}" \
EVIDENCE_DIR="$report" \
    build/qa-lifecycle/lifecycle-verify 2>&1 | tee "$report/verify.log"
status=${PIPESTATUS[0]}
echo "evidence: $report"
exit "$status"
