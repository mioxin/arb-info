#!/usr/bin/env bash
# Stage 10 acceptance: the real services on synthetic feeds, a Telegram double
# and the web workspace behind one HTTPS origin, driven by Playwright
# (qa/channels/browser), then the delivery faults (cmd/channels-verify).
set -euo pipefail
cd "$(dirname "$0")/../.."

# CHANNELS_ONLY=10,13 runs only those scenarios of the verifier, for local
# work: the browser part is left out, and the run is no acceptance.
partial=
if [[ -n ${CHANNELS_ONLY:-} ]]; then
    [[ -z ${CI:-} ]] || { echo "CHANNELS_ONLY is refused in CI: a partial run is no acceptance" >&2; exit 2; }
    partial="PARTIAL RUN, no acceptance: scenarios $CHANNELS_ONLY only"
fi

root=${CHANNELS_EVIDENCE:-.omo/evidence/qa-channels}
bin=build/qa-channels
mkdir -p "$root" "$bin"
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
# Secrets live outside the evidence, readable by this user only.
runtime=$(mktemp -d)
secrets=$runtime/secrets
git rev-parse --verify HEAD > "$report/revision.txt"
git status --porcelain > "$report/worktree-status.txt"
cp qa/channels/topology.json qa/channels/feeds-*.json "$report/"

source qa/ports.sh
source qa/nats.sh
source qa/metrics.sh
secret() { openssl rand -hex 16; }
take_ports QA_PG_PORT QA_REDIS_PORT QA_NATS_PORT
take_ports QA_WEB_PORT QA_API_PORT QA_FRONTEND_PORT telegram_port
export QA_PG_ADMIN_PASSWORD=$(secret) QA_PG_MIGRATE_PASSWORD=$(secret) QA_PG_APP_PASSWORD=$(secret) QA_PG_API_PASSWORD=$(secret) QA_PG_NOTIFIER_PASSWORD=$(secret) QA_PG_OPERATOR_PASSWORD=$(secret)
(umask 077 && printf '7000000001:%s' "$(secret)" > "$runtime/bot-token")
cat > "$secrets" <<END
postgres-admin-password $QA_PG_ADMIN_PASSWORD
postgres-migrate-password $QA_PG_MIGRATE_PASSWORD
postgres-app-password $QA_PG_APP_PASSWORD
postgres-api-password $QA_PG_API_PASSWORD
postgres-notifier-password $QA_PG_NOTIFIER_PASSWORD
postgres-operator-password $QA_PG_OPERATOR_PASSWORD
bot-token $(cat "$runtime/bot-token")
bot-token-secret $(cut -d: -f2 "$runtime/bot-token")
END
mkdir "$runtime/nats"
nats_keys "$runtime/nats"
nats_seeds "$runtime/nats" >> "$secrets"
project="arb-qa-channels-$$"
compose=(docker compose -p "$project" -f qa/channels/compose.yaml)
pids=()

# leak_scan always searches the evidence, whatever else is wrong. It fails on
# a leak, on an incomplete scan (all evidence files are then deleted), when
# the scan misses a planted secret or token, and when the browser part did not
# record every kind of secret.
leak_scan() {
    local kind failed=0 scanned=0 canary=$runtime/canary
    bash qa/channels/scan.sh "$secrets" "$report" 2>&1 || scanned=$?
    ((scanned == 0)) || failed=1
    if ((scanned != 0 && scanned != 3)); then
        find "$report" -type f -delete
        echo "the leak scan did not finish; all evidence files were deleted"
    fi
    mkdir -p "$canary"
    head -n 1 "$secrets" | cut -d' ' -f2 > "$canary/secret"
    printf 'arbk_%043d\n' 0 > "$canary/token"
    bash qa/channels/scan.sh "$secrets" "$canary" > /dev/null 2>&1
    for kind in secret token; do
        [[ ! -e $canary/$kind ]] || { echo "the leak scan missed a planted $kind"; failed=1; }
    done
    if ((browser_ran)); then
        for kind in password invitation session api-key binding-token; do
            grep -q "^$kind " "$secrets" || { echo "no $kind was recorded for the leak scan"; failed=1; }
        done
    fi
    return "$failed"
}

browser_ran=0
cleanup() {
    local rc=$?
    trap - EXIT
    trap '' INT TERM HUP # or the stack and unscanned evidence would stay behind
    set +e
    for pid in "${pids[@]}"; do kill -CONT "$pid"; kill "$pid"; done 2> /dev/null
    wait
    "${compose[@]}" logs --no-color > "$report/stack.log" 2>&1
    nats_refused_only 0 "${compose[@]}" || rc=$((rc == 0 ? 1 : rc))
    "${compose[@]}" down --volumes --rmi local --remove-orphans > /dev/null 2>&1 || rc=$((rc == 0 ? 1 : rc))
    echo "== leak scan =="
    if leak_scan > "$runtime/scan.log"; then
        echo "PASS leak scan"
    else
        echo "FAIL leak scan"
        rc=$((rc == 0 ? 1 : rc))
    fi
    cat "$runtime/scan.log"
    cp "$runtime/scan.log" "$report/leak-scan.txt"
    # Printed only now: the scan deleted a log that holds a secret.
    for log in browser channels-verify; do
        [[ ! -f $report/$log.log ]] || cat "$report/$log.log"
    done
    # What a stopped guided run asks to put back in Telegram; it has no link.
    if grep -qs '^RESTORE IN TELEGRAM: ' "$runtime/instructions.txt"; then
        cp -p "$runtime/instructions.txt" "$report/restore.txt"
    fi
    rm -rf -- "$runtime"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    echo "evidence: $report"
    [[ -z $partial ]] || echo "$partial"
    [[ ! -f $report/restore.txt ]] || { cat "$report/restore.txt"; echo "This text is also in $report/restore.txt"; }
    exit "$rc"
}
trap cleanup EXIT

echo "== build =="
CGO_ENABLED=0 go build -trimpath -o "$bin/" ./cmd/market-data ./cmd/arbitrage-engine ./cmd/api ./cmd/notifier \
    ./cmd/telegram-fake ./cmd/accessctl ./cmd/channels-verify ./docs/api/examples/wsclient
(cd frontend && npm ci --ignore-scripts && npm test && npm run build) > "$report/frontend.log" 2>&1
(cd qa/channels/browser && npm ci --ignore-scripts) > "$report/browser-install.log" 2>&1
browser_path=$(command -v google-chrome || command -v chromium || true)
if [[ -z $browser_path ]]; then
    (cd qa/channels/browser && npx playwright install chromium) >> "$report/browser-install.log" 2>&1
fi
echo "PASS build"

echo "== stack ($project) =="
"${compose[@]}" up -d --wait --wait-timeout 180 postgres redis nats > "$report/compose-up.log" 2>&1
"${compose[@]}" run --rm --no-deps provision-roles > "$report/provision-roles.log" 2>&1
"${compose[@]}" run --rm --no-deps migrate > "$report/migrate.log" 2>&1
"${compose[@]}" up -d --build frontend traefik >> "$report/compose-up.log" 2>&1
echo "PASS stack"

# wait_http NAME PID URL waits until a process answers, and fails when it ends.
wait_http() {
    local deadline=$((SECONDS + 60))
    until curl -kfsS --max-time 2 -o /dev/null "$3" 2> /dev/null; do
        [[ -z $2 ]] || kill -0 "$2" 2> /dev/null || { echo "$1 exited; see $1.log"; return 1; }
        ((SECONDS < deadline)) || { echo "$1 is not ready"; return 1; }
        sleep 0.2
    done
}

# start NAME PORT PROGRAM [VAR=VALUE ...] runs a service with only the given
# environment; its PID is left in $started.
start() {
    local name=$1 port=$2 program=$3
    shift 3
    env -i PATH="$PATH" HTTP_ADDR="127.0.0.1:$port" "$@" "$bin/$program" > "$report/$name.log" 2>&1 &
    started=$!
    pids+=("$started")
    wait_http "$name" "$started" "http://127.0.0.1:$port/ready"
}

echo "== services =="
web="https://127.0.0.1:$QA_WEB_PORT"
dsn() { echo "postgres://$1:$2@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"; }
# nats_as USER sets $nats, the address and the key of a service.
nats_as() { nats=("NATS_URL=nats://127.0.0.1:$QA_NATS_PORT" "$(< "$runtime/nats/nats-$1.env")"); }
redis="REDIS_URL=redis://127.0.0.1:$QA_REDIS_PORT/0"
topology=TOPOLOGY_FILE=qa/channels/topology.json
engine_dsn=$(dsn arb_app "$QA_PG_APP_PASSWORD")
api_dsn=$(dsn arb_api "$QA_PG_API_PASSWORD")

"$bin/telegram-fake" -listen "127.0.0.1:$telegram_port" > "$report/telegram-fake.log" 2>&1 &
pids+=("$!")
wait_http telegram-fake "$!" "http://127.0.0.1:$telegram_port/control/calls"

take_ports port
nats_as engine
start arbitrage-engine "$port" arbitrage-engine "${nats[@]}" "$redis" "$topology" "POSTGRES_DSN=$engine_dsn"
engine=$started
# One process per venue, so that a single venue can stop. The archive store
# is not needed: its outage does not stop a feed (docs/decisions/archive.md).
declare -A feed
nats_as market-data
for venue in binance okx bybit; do
    take_ports port
    start "market-data-$venue" "$port" market-data "${nats[@]}" "MARKET_FEEDS=qa/channels/feeds-$venue.json" \
        ARCHIVE_S3_ENDPOINT=http://127.0.0.1:1 ARCHIVE_S3_BUCKET=none AWS_REGION=none \
        AWS_ACCESS_KEY_ID=none AWS_SECRET_ACCESS_KEY=none
    feed[$venue]=$started
done
start api "$QA_API_PORT" api "$redis" "$topology" "POSTGRES_DSN=$api_dsn" TELEGRAM_BOT_USERNAME=qa_bot \
    API_TRUSTED_PROXIES=127.0.0.1/32 API_RATE_AUTH_PER_MINUTE=60
notifier_dsn=$(dsn arb_notifier "$QA_PG_NOTIFIER_PASSWORD")
take_ports port
nats_as notifier
start notifier "$port" notifier "${nats[@]}" "POSTGRES_DSN=$notifier_dsn" \
    "TELEGRAM_BOT_TOKEN_FILE=$runtime/bot-token" "TELEGRAM_API_URL=http://127.0.0.1:$telegram_port" \
    TELEGRAM_ALLOW_INSECURE_API_URL=1 "WEB_BASE_URL=$web"
notifier=$started
wait_http traefik "" "$web/v1/clock"
wait_http frontend "" "$web/"
echo "PASS services"
curl -fsS --max-time 5 "http://127.0.0.1:$QA_API_PORT/metrics" > "$report/metrics-api.txt"
metrics_are_closed "$report" "$report/metrics-api.txt" "$web" curl -sk --max-time 5
echo "PASS the metrics are closed to the public address"

status=0
if [[ -n $partial ]]; then
    echo "$partial"
else
    echo "== browser scenarios =="
    browser_ran=1
    (
        cd qa/channels/browser
        CHANNELS_WEB_URL=$web \
        CHANNELS_API_URL=http://127.0.0.1:$QA_API_PORT \
        CHANNELS_TELEGRAM_URL=http://127.0.0.1:$telegram_port \
        CHANNELS_BIN=$OLDPWD/$bin \
        CHANNELS_REPORT=$report \
        CHANNELS_SECRETS=$secrets \
        CHANNELS_OKX_PID=${feed[okx]} \
        CHANNELS_COMPOSE="docker compose -p $project -f $OLDPWD/qa/channels/compose.yaml" \
        CHANNELS_CHROMIUM_PATH=$browser_path \
        POSTGRES_DSN=$api_dsn \
            npm test
    ) > "$report/browser.log" 2>&1 || status=$?
    ((status == 0)) || { echo "FAIL browser scenarios"; exit "$status"; }
    echo "PASS browser scenarios"
fi

echo "== delivery fault scenarios =="
# The verifier stops and restarts its own engine and notifier. The feeds and
# the API stay. A replayed event must still be valid, so that scenario gives
# the engine a longer age limit; the feeds keep theirs, which only says when a
# venue's book is stale.
kill "$engine" && kill "$notifier" || { echo "the engine or the notifier died during the browser scenarios; see its log"; exit 1; }
wait "$engine" "$notifier" || true
for i in "${!pids[@]}"; do
    [[ ${pids[i]} != "$engine" && ${pids[i]} != "$notifier" ]] || unset "pids[i]"
done
jq '.max_age_ms = 60000' qa/channels/topology.json > "$report/topology-replay.json"
# In the background, so that cleanup ends the verifier, which ends its own
# services, before the leak scan, also when only this script is terminated.
# Without the traps such a run would record the exit code 0.
trap 'exit 143' TERM
trap 'exit 129' HUP
# Only a guided Telegram run writes to stdout: the steps the person has to
# take, without a link or a secret. Those are in the instructions file.
if [[ ${QA_TELEGRAM_LIVE:-} == rehearsal ]]; then
    # A script takes the person's part, on the double only.
    python3 -I qa/channels/person.py "http://127.0.0.1:$telegram_port" "$runtime/instructions.txt" \
        "${QA_TELEGRAM_PERSON:-willing}" > "$report/person.log" 2>&1 &
    pids+=("$!")
fi
CHANNELS_INSTRUCTIONS=$runtime/instructions.txt \
CHANNELS_API_URL=http://127.0.0.1:$QA_API_PORT \
CHANNELS_TELEGRAM_URL=http://127.0.0.1:$telegram_port \
CHANNELS_WEB_URL=$web \
CHANNELS_BIN=$bin \
CHANNELS_REPORT=$report \
CHANNELS_SECRETS=$secrets \
TELEGRAM_BOT_TOKEN_FILE=$runtime/bot-token \
TOPOLOGY_FILE=qa/channels/topology.json \
REPLAY_TOPOLOGY_FILE=$report/topology-replay.json \
ENGINE_DSN=$engine_dsn \
API_DSN=$api_dsn \
NOTIFIER_DSN=$notifier_dsn \
NATS_URL=nats://127.0.0.1:$QA_NATS_PORT \
REDIS_URL=redis://127.0.0.1:$QA_REDIS_PORT/0 \
    "$bin/channels-verify" 2> "$report/channels-verify.log" &
pids+=("$!")
wait "$!" || status=$?
((status == 0)) && echo "PASS delivery fault scenarios" || echo "FAIL delivery fault scenarios"
exit "$status"
