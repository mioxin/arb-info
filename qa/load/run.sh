#!/usr/bin/env bash
# Load run of stage 11: the real services on the rendered load profile, with
# durable volumes, measured by 100 streams, a REST reader and a browser
# (cmd/load-verify). docs/operations/load-runs.md explains how to use it.
#
#   qa/load/run.sh functional | ramp | overload | burst
#
#   LOAD_RATE         updates/s of every market; for overload the measured ceiling
#   LOAD_PROFILE      another profile in this repository, for a trial run
#   LOAD_MIN_FREE_GB  the run stops before the disk has less left (default 15)
#   LOAD_EVIDENCE     where the results go; must be on the disk of the Docker volumes
set -euo pipefail
cd "$(dirname "$0")/../.."

mode=${1:?usage: qa/load/run.sh functional|ramp|overload|burst}
profile=${LOAD_PROFILE:-qa/load/profile.yaml}
export LOAD_MIN_FREE_GB=${LOAD_MIN_FREE_GB:-15}
root=${LOAD_EVIDENCE:-.omo/evidence/qa-load}
bin=$PWD/build/qa-load
mkdir -p "$root" "$bin"

die() { echo "load run: $*" >&2; exit 1; }
disk() { df --output="$1" "$2" | tail -n 1 | tr -d ' '; }
free_gb=$(($(disk avail "$root") / 1024 / 1024))
((free_gb >= LOAD_MIN_FREE_GB)) || die "only $free_gb GB of disk are free, the limit is $LOAD_MIN_FREE_GB GB"
if [[ $(disk source "$root") != "$(disk source "$(docker info --format '{{.DockerRootDir}}')")" ]]; then
    [[ $mode == functional ]] || die "LOAD_EVIDENCE must be on the disk that holds the Docker volumes"
    echo "WARNING: the environment record measures another disk than the one of the Docker volumes"
fi

report=$(mktemp -d "$(realpath "$root")/$mode.XXXXXXXX")
# Secrets live outside the evidence, readable by this user only.
runtime=$(mktemp -d)
secrets=$runtime/secrets
git status --porcelain > "$report/worktree-status.txt"
cp "$profile" "$report/profile.yaml"

source qa/ports.sh
take_ports QA_PG_PORT QA_REDIS_PORT QA_NATS_PORT QA_S3_PORT QA_WEB_PORT QA_API_PORT QA_FRONTEND_PORT
QA_S3_KEY=$(openssl rand -hex 16) # a name, not a secret; the object store logs it
export QA_S3_KEY
(umask 077 && : > "$secrets")
for name in QA_PG_ADMIN_PASSWORD QA_PG_MIGRATE_PASSWORD QA_PG_APP_PASSWORD QA_PG_NOTIFIER_PASSWORD QA_S3_SECRET LOAD_PASSWORD; do
    export "$name=$(openssl rand -hex 16)"
    echo "$name ${!name}" >> "$secrets"
done

# The system and the clients get CPUs of their own when there are enough.
system=$(grep -oP 'system_threads: \K\d+' "$profile")
clients=$(grep -oP 'client_threads: \K\d+' "$profile")
export LOAD_SYSTEM_CPUS='' LOAD_PINNED=0 LOAD_BIN=$bin
on_client_cpus=()
if (($(nproc) >= system + clients)); then
    LOAD_SYSTEM_CPUS=0-$((system - 1)) LOAD_PINNED=1 LOAD_BIN=$runtime/bin
    on_client_cpus=(taskset -c "$system-$((system + clients - 1))")
elif [[ $mode != functional ]]; then
    die "a measurement needs $((system + clients)) CPU threads, this machine has $(nproc)"
fi

project="arb-qa-load-$$"
compose=(docker compose -p "$project" -f "$PWD/qa/load/compose.yaml")
verifier=

cleanup() {
    local rc=$?
    trap - EXIT
    trap '' INT TERM HUP # or the stack and unscanned evidence would stay behind
    set +e
    # The verifier ends its services and the browser.
    [[ -z $verifier ]] || { kill "$verifier"; wait "$verifier"; } 2> /dev/null
    "${compose[@]}" logs --no-color > "$report/stack.log" 2>&1
    "${compose[@]}" down --volumes --rmi local --remove-orphans > "$runtime/down.log" 2>&1 ||
        { echo "FAIL the stack was not removed:"; cat "$runtime/down.log"; rc=$((rc == 0 ? 1 : rc)); }
    if bash qa/channels/scan.sh "$secrets" "$report"; then
        echo "PASS leak scan"
    else
        local scanned=$?
        # 3: only the files with a leak had to go.
        ((scanned == 3)) || find "$report" -type f -delete
        echo "FAIL leak scan"
        rc=$((rc == 0 ? 1 : rc))
    fi
    rm -rf -- "$runtime"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    echo "evidence: $report"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

echo "== build =="
CGO_ENABLED=0 go build -trimpath -o "$bin/" \
    ./cmd/market-data ./cmd/arbitrage-engine ./cmd/api ./cmd/notifier ./cmd/load-verify
if ((LOAD_PINNED)); then
    mkdir "$LOAD_BIN"
    for service in market-data arbitrage-engine api notifier; do
        printf '#!/bin/sh\nexec taskset -c %s "%s"\n' "$LOAD_SYSTEM_CPUS" "$bin/$service" > "$LOAD_BIN/$service"
        chmod +x "$LOAD_BIN/$service"
    done
fi
(cd frontend && npm ci --ignore-scripts && npm run build) > "$report/frontend.log" 2>&1
(cd qa/channels/browser && npm ci --ignore-scripts) > "$report/browser-install.log" 2>&1
LOAD_CHROMIUM_PATH=$(command -v google-chrome || command -v chromium || true)
export LOAD_CHROMIUM_PATH
if [[ -z $LOAD_CHROMIUM_PATH ]]; then
    (cd qa/channels/browser && npx playwright install chromium) >> "$report/browser-install.log" 2>&1
fi
echo "PASS build"

# Before the stack starts, so that it counts the other containers. The error
# text can hold a path, which does not belong into a published log.
if ! "$bin/load-verify" env -profile "$profile" -out "$report/environment.json" 2> "$runtime/env.log"; then
    sed -E 's#(/[^/ :]+)+#PATH#g' "$runtime/env.log" >&2
    exit 1
fi
if [[ $mode != functional && $(jq -r .clock_synchronized "$report/environment.json") != yes ]]; then
    die "the clock of this machine is not synchronized"
fi

echo "== stack ($project) =="
"${compose[@]}" up -d --wait --wait-timeout 180 postgres redis nats s3 > "$report/compose-up.log" 2>&1
"${compose[@]}" run --rm --no-deps provision-roles > "$report/provision-roles.log" 2>&1
"${compose[@]}" run --rm --no-deps migrate > "$report/migrate.log" 2>&1
"${compose[@]}" up -d --build frontend traefik >> "$report/compose-up.log" 2>&1
echo "PASS stack"

echo "== $mode run =="
dsn() { echo "postgres://$1:$2@127.0.0.1:$QA_PG_PORT/arb?sslmode=disable"; }
# In the background, so that cleanup can end it when this script is stopped.
NATS_URL=nats://127.0.0.1:$QA_NATS_PORT \
REDIS_URL=redis://127.0.0.1:$QA_REDIS_PORT/0 \
POSTGRES_DSN=$(dsn arb_app "$QA_PG_APP_PASSWORD") \
NOTIFIER_DSN=$(dsn arb_notifier "$QA_PG_NOTIFIER_PASSWORD") \
ARCHIVE_S3_ENDPOINT=http://127.0.0.1:$QA_S3_PORT \
ARCHIVE_S3_BUCKET=arb-archive \
AWS_REGION=us-east-1 \
AWS_ACCESS_KEY_ID=$QA_S3_KEY \
AWS_SECRET_ACCESS_KEY=$QA_S3_SECRET \
LOAD_API_ADDR=127.0.0.1:$QA_API_PORT \
LOAD_WEB_URL=https://127.0.0.1:$QA_WEB_PORT \
QA_COMPOSE="${compose[*]}" \
    "${on_client_cpus[@]}" "$bin/load-verify" run -profile "$profile" -mode "$mode" -rate "${LOAD_RATE:-0}" -out "$report" \
    > >(tee "$report/load-verify.log") 2>&1 &
verifier=$!
status=0
wait "$verifier" || status=$?
verifier=
exit "$status"
