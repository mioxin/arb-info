#!/usr/bin/env bash
set -euo pipefail
report=$1
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
project="arb-smoke-${ARB_LOCAL_ENV_DIR##*.}"
compose=(docker compose -p "${project,,}" -f compose.yaml -f deploy/compose/apps.yaml)
dc() { "${compose[@]}" "$@"; }
services=(market-data arbitrage-engine api notifier)
cleanup() {
    local rc=$?
    dc down --volumes --rmi local --remove-orphans || rc=1
    rm -- "$ARB_LOCAL_ENV_DIR"/{postgres,database,migrate,s3}.env || rc=1
    rmdir -- "$ARB_LOCAL_ENV_DIR" || rc=1
    exit "$rc"
}
trap cleanup EXIT

dc config --format json | jq '.services | map_values({image, depends_on, build_args: .build.args})' > "$report/compose-graph.json"
dc build "${services[@]}" frontend
dc up -d --wait --wait-timeout 180
declare -A base
for svc in "${services[@]}" frontend; do
    address=$(dc port "$svc" 8080)
    base[$svc]="http://$address"
done
expect_http() {
    local svc=$1 path=$2 expected=$3 actual deadline=$((SECONDS+15))
    while (( SECONDS < deadline )); do
        actual=$(curl --noproxy '*' -s -o /dev/null -w '%{http_code}' --max-time 2 "${base[$svc]}$path") || actual=000
        if [[ $actual == "$expected" ]]; then
            printf '%s %s %s\n' "$svc" "$path" "$actual"
            return
        fi
        sleep 0.2
    done
    echo "$svc $path: expected $expected, observed $actual" >&2
    return 1
}
for svc in "${services[@]}"; do
    expect_http "$svc" /health 200
    expect_http "$svc" /ready 200
done
expect_http frontend / 200
curl --noproxy '*' -fsS --max-time 2 "${base[frontend]}/" | cmp - frontend/dist/index.html

dc stop postgres
for svc in arbitrage-engine api notifier; do
    expect_http "$svc" /ready 503
    expect_http "$svc" /health 200
done
expect_http market-data /ready 200
dc up -d --wait --wait-timeout 120 postgres
for svc in arbitrage-engine api notifier; do expect_http "$svc" /ready 200; done

dc stop redis
expect_http api /ready 503
expect_http api /health 200
expect_http arbitrage-engine /ready 200
dc up -d --wait --wait-timeout 120 redis
expect_http api /ready 200

dc stop s3
expect_http market-data /ready 503
expect_http market-data /health 200
expect_http api /ready 200
dc up -d --wait --wait-timeout 120 s3
expect_http market-data /ready 200

dc stop victoriametrics
expect_http market-data /ready 503
expect_http market-data /health 200
expect_http api /ready 200
dc start victoriametrics
expect_http market-data /ready 200

dc stop nats
for svc in "${services[@]}"; do
    expect_http "$svc" /ready 503
    expect_http "$svc" /health 200
done
dc start nats
for svc in "${services[@]}"; do expect_http "$svc" /ready 200; done

started=$SECONDS
timeout 10s "${compose[@]}" stop --timeout 7 "${services[@]}"
for svc in "${services[@]}"; do
    id=$(dc ps --all --quiet "$svc")
    state=$(docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}' "$id")
    [[ $state == 'exited 0 false' ]] || { echo "$svc: $state" >&2; exit 1; }
    echo "$svc SIGTERM: $state"
done
echo "Group shutdown completed in $((SECONDS-started)) seconds"
bash qa/smoke/scan.sh "$report" "${compose[@]}"
