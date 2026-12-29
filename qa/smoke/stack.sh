#!/usr/bin/env bash
set -euo pipefail
report=$1
source qa/nats.sh
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
suffix=${ARB_LOCAL_ENV_DIR##*.}
project="arb-smoke-${suffix,,}"
compose=(docker compose -p "$project" -f compose.yaml -f deploy/compose/apps.yaml -f deploy/compose/monitoring.yaml)
dc() { "${compose[@]}" "$@"; }
services=(market-data arbitrage-engine api notifier)
cleanup() {
    local rc=$?
    if ! dc down --volumes --rmi local --remove-orphans >/dev/null 2>&1; then
        printf 'Compose teardown failed for project %s; credentials retained at %s\n' \
            "$project" "$ARB_LOCAL_ENV_DIR" >&2
        exit "$((rc == 0 ? 1 : rc))"
    fi
    if ! rm -- "$ARB_LOCAL_ENV_DIR"/{postgres,database,api,notifier,operator,migrate,s3,grafana,nats-engine,nats-market-data,nats-notifier}.env \
        "$ARB_LOCAL_ENV_DIR"/{nats-operator.seed,nats-users.conf} \
        "$ARB_LOCAL_ENV_DIR/probe/api-key"; then
        rc=$((rc == 0 ? 1 : rc))
    fi
    if ! rmdir -- "$ARB_LOCAL_ENV_DIR"/probe "$ARB_LOCAL_ENV_DIR"; then
        rc=$((rc == 0 ? 1 : rc))
    fi
    exit "$rc"
}
trap cleanup EXIT

dc config --format json | jq '.services | map_values({image, depends_on, build_args: .build.args})' > "$report/compose-graph.json"
dc build nats "${services[@]}" frontend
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

# Package scans cannot prove the Redis server binary; check it directly against
# the version documented by the pinned image reference.
redis_image=$(dc config --format json | jq -r '.services.redis.image')
expected_redis=${redis_image#*:}; expected_redis=${expected_redis%%-*}
redis_version=$(dc exec -T redis redis-cli --raw INFO server \
    | awk -F: '/^redis_version:/{sub(/\r$/, "", $2); print $2}')
if [[ $redis_version != "$expected_redis" ]]; then
    echo "redis server version $redis_version, want $expected_redis (image $redis_image)" >&2
    exit 1
fi
echo "redis server version: $redis_version ($redis_image)"

# What the services really show must be in the catalog of metrics. Requests
# that carry an ID, an unknown path or an unknown method come first: none of
# them may become a label.
for request in "GET /v1/clock" "GET /v1/signals" "GET /v1/stream" "GET /v1/nobody/7b0c" "BREW /v1/clock" "GET /v1/" \
    "DELETE /v1/keys/3f1c0a52-8f0e-4d63-9a1c-5b7e2d904411" "PUT /v1/admin/users/someone/grants/read"; do
    curl --noproxy '*' -s -o /dev/null --max-time 2 -X "${request% *}" "${base[api]}${request#* }"
done
expect_http market-data /v1/archive/status 200
expect_http arbitrage-engine /v1/partitions 200
targets=()
for svc in "${services[@]}"; do targets+=("$svc=${base[$svc]}"); done
# The notifier leads and the engine binds its consumers shortly after they
# are ready, and only then show all metrics.
deadline=$((SECONDS+20))
until problems=$(build/metrics-verify -feeds deploy/feeds/demo.json -topology deploy/topology/demo.json \
    -report "$report" "${targets[@]}" 2>&1); do
    (( SECONDS < deadline )) || { printf '%s\n' "$problems" >&2; exit 1; }
    sleep 1
done
printf '%s\n' "$problems"

dc stop postgres
for svc in arbitrage-engine api notifier; do
    expect_http "$svc" /ready 503
    expect_http "$svc" /health 200
done
expect_http market-data /ready 200
dc up -d --wait --wait-timeout 120 postgres
for svc in arbitrage-engine api notifier; do expect_http "$svc" /ready 200; done

dc stop redis
for svc in arbitrage-engine api; do
    expect_http "$svc" /ready 503
    expect_http "$svc" /health 200
done
dc up -d --wait --wait-timeout 120 redis
# The engine restores the projection epoch of the empty Redis; the API
# mirror becomes ready again on it.
for svc in arbitrage-engine api; do expect_http "$svc" /ready 200; done

# Archive and metric-store outages must not make the collector unready
# (spec 4.2/4.4); they are reported on /v1/archive/status instead.
dc stop s3
expect_http market-data /ready 200
expect_http market-data /health 200
expect_http api /ready 200
dc up -d --wait --wait-timeout 120 s3
expect_http market-data /ready 200

# The store collects from every service and from the probe, with the shipped
# files. A sample is visible after about 30 seconds.
jobs='["api","api-probe","arbitrage-engine","market-data","notifier"]'
deadline=$((SECONDS+120))
until up=$(dc exec -T victoriametrics wget -qO- 'http://127.0.0.1:8428/api/v1/query?query=min%20by%20(job)%20(up)') &&
    jq -e --argjson jobs "$jobs" '[.data.result[] | select(.value[1] == "1") | .metric.job] | sort == $jobs' <<< "$up" > /dev/null; do
    (( SECONDS < deadline )) || { echo "VictoriaMetrics does not collect all of $jobs: $up" >&2; exit 1; }
    sleep 2
done
echo "VictoriaMetrics collects all of $jobs"

dc stop victoriametrics
expect_http market-data /ready 200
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

running=$(timeout -k 1s 10s "${compose[@]}" ps --status running --no-trunc \
    --format '{{.Service}} {{.ID}}' "${services[@]}")
declare -A running_ids=()
while read -r svc id; do
    [[ -n $svc ]] || continue
    if [[ ! $id =~ ^[0-9a-f]{64}$ || ${running_ids[$svc]+present} ]]; then
        echo "$svc: expected exactly one running container with a full ID" >&2
        exit 1
    fi
    running_ids[$svc]=$id
done <<< "$running"

ids=()
event_filters=()
for svc in "${services[@]}"; do
    id=${running_ids[$svc]-}
    [[ -n $id ]] || { echo "$svc: no running container before SIGTERM" >&2; exit 1; }
    ids+=("$id")
    event_filters+=(--filter "container=$id")
    echo "$svc running before SIGTERM: $id"
done

started=$SECONDS
deadline=$((started+10))
before_deadline() {
    local remaining=$((deadline-SECONDS))
    (( remaining > 0 )) || { echo "Group shutdown observation timed out" >&2; return 1; }
    timeout -k 1s "${remaining}s" "$@"
}

since=$(date +%s.%N)
before_deadline docker stop --signal SIGTERM --timeout 7 "${ids[@]}"
states=$(before_deadline docker inspect --type container \
    --format '{{.Id}} {{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.State.FinishedAt}}' "${ids[@]}")
# Replay the daemon's recorded events after stop; no subscriber startup race.
before_deadline docker events --since "$since" --until "$(date +%s.%N)" \
    --filter type=container "${event_filters[@]}" \
    --filter event=kill --filter event=die --filter event=stop --format '{{json .}}' \
    > "$report/shutdown-events.jsonl"

for svc in "${services[@]}"; do
    id=${running_ids[$svc]}
    read -r inspected status code oom finished_at <<< "$(awk -v id="$id" '$1 == id' <<< "$states")"
    if [[ $inspected != "$id" || $status != exited || $code != 0 || $oom != false ]]; then
        echo "$svc ($id): expected exited 0 false, observed $status $code $oom" >&2
        exit 1
    fi
    finished=$(date -d "$finished_at" +%s.%N)
    if [[ $finished < $since ]]; then
        echo "$svc ($id): exited before the group stop" >&2
        exit 1
    fi
    before_deadline jq -es --arg id "$id" --arg svc "$svc" '
        map(select(.Actor.ID == $id) |
            if .Action == "kill" then "kill:\(.Actor.Attributes.signal)"
            elif .Action == "die" then "die:\(.Actor.Attributes.exitCode)"
            else .Action end) as $actions |
        if $actions == ["kill:15", "die:0", "stop"] or $actions == ["kill:15", "stop", "die:0"]
        then true else error("\($svc) (\($id)): unexpected shutdown events: \($actions)") end
    ' "$report/shutdown-events.jsonl" > /dev/null
    echo "$svc ($id) SIGTERM: $status $code $oom at $finished_at"
done
(( SECONDS < deadline )) || { echo "Group shutdown observation timed out" >&2; exit 1; }
echo "Group shutdown completed in $((SECONDS-started)) seconds"
nats_refused_only 0 dc
bash qa/smoke/scan.sh "$report" "${compose[@]}"
