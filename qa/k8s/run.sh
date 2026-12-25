#!/usr/bin/env bash
# make qa-k8s: installs the charts of deploy/helm on a throwaway k3d cluster
# and checks them from outside. cluster.sh makes sure that no other cluster is
# touched.
set -euo pipefail
shopt -s inherit_errexit
cd "$(dirname "$0")/../.."

root=${K8S_EVIDENCE:-.omo/evidence/qa-k8s}
mkdir -p "$root"
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
# Credentials and the kubeconfig live outside the evidence.
runtime=$(mktemp -d)
secrets=$runtime/secrets
# For a call that forgets cluster.sh: it finds no cluster at all.
export KUBECONFIG=$runtime/no-cluster
git rev-parse --verify HEAD > "$report/revision.txt"
git status --porcelain > "$report/worktree-status.txt"

source qa/ports.sh
source qa/k8s/cluster.sh
source qa/k8s/values.sh
source qa/k8s/policies.sh
tag=qa$$
created=0
pids=()
clients=()
images=()

# diagnose saves what explains a failure, also after a success.
diagnose() {
    local namespace pod restarts
    kubectl get pods --all-namespaces -o wide > "$report/pods.txt"
    kubectl get events --all-namespaces --sort-by=.lastTimestamp > "$report/events.txt"
    kubectl -n arb describe pods > "$report/describe.txt"
    helm -n arb list > "$report/releases.txt"
    kubectl get pods --all-namespaces -o json | jq -r '.items[]
        | select(.metadata.namespace == "arb" or .metadata.labels["app.kubernetes.io/name"] == "traefik")
        | [.metadata.namespace, .metadata.name, ([.status.containerStatuses[]?.restartCount] | add // 0)] | join(" ")' |
        while read -r namespace pod restarts; do
            kubectl -n "$namespace" logs "$pod" --all-containers --prefix > "$report/$pod.log" < /dev/null
            ((restarts == 0)) || kubectl -n "$namespace" logs "$pod" --previous > "$report/$pod-previous.log" < /dev/null
        done
} 2>> "$report/diagnose-errors.txt"

cleanup() {
    local rc=$?
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    ((created == 0)) || diagnose
    if ((rc != 0)) && grep -qiE 'toomanyrequests|429 Too Many Requests|pull rate limit' "$report"/*.txt; then
        echo "NOTE: a registry refused a download because of its rate limit; see events.txt. This is no failure of the charts."
    fi
    for pid in "${pids[@]}"; do kill "$pid"; done 2> /dev/null
    wait
    ((${#clients[@]} == 0)) || docker rm -f "${clients[@]}" > /dev/null
    if ((created)); then
        cluster_delete > "$report/delete.log" 2>&1 || rc=$((rc == 0 ? 1 : rc))
        if [[ -n $(docker ps -aq --filter "label=k3d.cluster=$cluster_name"
            docker volume ls -q --filter "name=$cluster_name"
            docker network ls -q --filter "name=$cluster_name") ]]; then
            echo "FAIL parts of the cluster are left"
            rc=$((rc == 0 ? 1 : rc))
        fi
    fi
    ((${#images[@]} == 0)) || docker image rm "${images[@]}" > /dev/null
    echo "== leak scan =="
    leak_scan || rc=$((rc == 0 ? 1 : rc))
    rm -rf -- "$runtime"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    echo "evidence: $report"
    exit "$rc"
}

# leak_scan searches the evidence for the credentials of this run. A planted
# one shows that the search works.
leak_scan() {
    local rc=0 scanned=0
    [[ -s $secrets ]] || { echo "no credentials were made, nothing to search"; return 0; }
    mkdir -p "$runtime/canary"
    head -n 1 "$secrets" | cut -d' ' -f2 > "$runtime/canary/planted"
    bash qa/channels/scan.sh "$secrets" "$runtime/canary" > /dev/null 2>&1
    [[ ! -e $runtime/canary/planted ]] || { echo "FAIL the scan missed a planted credential"; rc=1; }
    bash qa/channels/scan.sh "$secrets" "$report" 2>&1 || scanned=$?
    if ((scanned != 0 && scanned != 3)); then
        find "$report" -type f -delete
        echo "the leak scan did not finish; all evidence files were deleted"
    fi
    ((scanned == 0)) || { echo "FAIL leak scan"; rc=1; }
    return "$rc"
}
trap cleanup EXIT

step_start=$SECONDS
pass() { echo "PASS $1 ($((SECONDS - step_start)) s)"; step_start=$SECONDS; }
fail() { echo "FAIL $*"; exit 1; }

# retry NAME COMMAND... tries a download three times.
retry() {
    local name=$1 attempt
    shift
    for attempt in 1 2 3; do
        "$@" >> "$report/downloads.log" 2>&1 && return 0
        echo "download of $name failed, attempt $attempt of 3" >> "$report/downloads.log"
        ((attempt == 3)) || sleep $((attempt * 15))
    done
    if tail -n 20 "$report/downloads.log" | grep -qiE 'toomanyrequests|429 Too Many Requests|rate limit'; then
        echo "RATE LIMIT: the registry refuses $name for now. The charts were not tested."
    else
        echo "DOWNLOAD FAILED: $name; see downloads.log. The charts were not tested."
    fi
    return 1
}
# host_image IMAGE downloads an image to this machine unless it is here.
host_image() { docker image inspect "$1" > /dev/null 2>&1 || retry "$1" docker pull --quiet "$1"; }

sql() { kubectl -n arb exec postgres-0 -- psql -X -A -t -v ON_ERROR_STOP=1 -h /var/run/postgresql -U arb -d arb -c "$1"; }

echo "== build =="
tools=$(bash qa/k8s/tools.sh)
cluster_init "$tools" "$runtime/cluster" "$tag"
services=(api arbitrage-engine market-data notifier)
CGO_ENABLED=0 go build -trimpath -o build/ "${services[@]/#/./cmd/}" ./cmd/accessctl
(cd frontend && npm ci --ignore-scripts && npm run build) > "$report/frontend.log" 2>&1
(cd qa/channels/browser && npm ci --ignore-scripts) > "$report/browser-install.log" 2>&1
browser_path=$(command -v google-chrome || command -v chromium || true)
if [[ -z $browser_path ]]; then
    (cd qa/channels/browser && npx playwright install chromium) >> "$report/browser-install.log" 2>&1
fi
# image NAME CONTEXT [ARG...] builds a local image.
image() {
    images+=("arb-qa.invalid/$1:$tag")
    retry "the base of $1, or its build" docker build --quiet --tag "arb-qa.invalid/$1:$tag" "${@:3}" "$2"
}
for name in "${services[@]}"; do image "$name" . --build-arg "SERVICE=$name"; done
image frontend frontend
image nats deploy/nats
pass "build"

echo "== cluster =="
for name in "$K3S_IMAGE" "$K3D_TOOLS_IMAGE" "$PROBE_IMAGE"; do host_image "$name"; done
api_port='' https_port='' database_port=''
take_ports api_port https_port database_port
# Otherwise the clean-up would remove what another run made.
[[ -z $(docker ps -aq --filter "label=k3d.cluster=$cluster_name") ]] || fail "a cluster $cluster_name exists already"
created=1
cluster_create "$api_port" "$https_port" > "$report/create.log" 2>&1
cluster_import "${images[@]}" > "$report/import.log" 2>&1
pass "cluster k3d-$cluster_name"
# Before the installation, so that a slow registry does not look like a failed
# one.
node=k3d-$cluster_name-server-0
for chart in arb-stores arb; do
    chart_values "$chart" "$tag"
    chart template "$chart" "deploy/helm/$chart" -f "deploy/helm/$chart/values-qa.yaml" "${values[@]}" 2> /dev/null
done | "$tools/yq" --no-doc '.spec.template.spec.containers[].image' | grep '@sha256:' | sort -u > "$report/pulled-images.txt"
echo "$PROBE_IMAGE" >> "$report/pulled-images.txt"
while read -r name; do
    retry "$name" docker exec "$node" crictl pull "$name" < /dev/null
done < "$report/pulled-images.txt"
pass "images in the cluster"

echo "== 1: first install =="
(umask 077 && mv "$(deploy/compose/init-credentials.sh)" "$runtime/credentials")
grep -hE '_PASSWORD=|_KEY=' "$runtime"/credentials/{postgres,s3}.env | sed 's/=/ /' > "$secrets"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj /CN=arb.localhost \
    -addext subjectAltName=DNS:arb.localhost -keyout "$runtime/tls.key" -out "$runtime/tls.crt" 2> /dev/null
# "restricted" refuses every pod that could run as root or gain rights.
kubectl create namespace arb > /dev/null
kubectl label namespace arb pod-security.kubernetes.io/enforce=restricted > /dev/null
deploy/helm/create-secrets.sh "$runtime/credentials" | kubectl -n arb apply --server-side -f - > "$report/secrets.log"
kubectl -n arb create secret tls arb-tls --cert "$runtime/tls.crt" --key "$runtime/tls.key" >> "$report/secrets.log"
# install CHART runs the command of deploy/helm/README.md.
install() {
    chart_values "$1" "$tag"
    helm upgrade --install "$1" "deploy/helm/$1" --namespace arb -f "deploy/helm/$1/values-qa.yaml" "${values[@]}" \
        --wait --timeout 5m > "$report/install-$1.log" 2>&1 || { cat "$report/install-$1.log"; fail "install of $1"; }
}
install arb-stores
pass "install of arb-stores"
install arb
pass "install of arb"
kubectl -n kube-system rollout status deployment/traefik --timeout=120s > /dev/null

kubectl -n arb get jobs,pods -o json > "$report/install.json"
jq -e '
    (.items | map(select(.kind == "Job")) | map({key: .metadata.name, value: .status}) | from_entries) as $jobs
    | $jobs["provision-roles"].succeeded == 1 and $jobs.migrate.succeeded == 1
    and $jobs["provision-roles"].completionTime <= $jobs.migrate.startTime
    and all(.items[] | select(.kind == "Pod" and (.metadata.labels["app.kubernetes.io/name"]
            | IN("api", "arbitrage-engine", "market-data", "notifier", "frontend")));
        .metadata.creationTimestamp >= $jobs.migrate.completionTime)
' "$report/install.json" > /dev/null || fail "the jobs did not run in order before the services"
version=$(sql 'SELECT max(version_id) FROM public.goose_db_version WHERE is_applied')
newest=$(find migrations -maxdepth 1 -name '*.sql' -printf '%f\n' | sort | tail -n 1 | sed 's/_.*//; s/^0*//')
[[ $version == "$newest" ]] || fail "the database has version $version, not $newest"
jq -e '[.items[] | select(.kind == "Pod" and .status.phase == "Running") | .status.containerStatuses[0]]
    | length == 15 and all(.ready)' "$report/install.json" > /dev/null ||
    { kubectl -n arb get pods; fail "15 ready pods are expected"; }
# The cluster allows the connections of a new pod only after a moment. A
# service that is refused in that moment ends and starts again. No other
# reason is accepted, only one restart, and none after the installation.
jq -r '.items[] | select(.kind == "Pod") | . as $pod | .status.containerStatuses[] | select(.restartCount > 0)
    | [$pod.metadata.labels["app.kubernetes.io/name"], .restartCount, $pod.metadata.name] | join(" ")' \
    "$report/install.json" > "$report/restarted.txt"
while read -r app count name; do
    [[ $app =~ ^(arbitrage-engine|market-data|notifier)$ && $count == 1 ]] || fail "$name restarted $count times"
    kubectl -n arb logs "$name" --previous < /dev/null > "$report/$name-first.log"
    grep -qE 'no servers available for connection|connection refused' "$report/$name-first.log" ||
        { cat "$report/$name-first.log"; fail "$name restarted for another reason than a refused connection"; }
    echo "note: $name was refused at its first start and started again"
done < "$report/restarted.txt"
# restarts prints the number of restarts in the namespace.
restarts() { kubectl -n arb get pods -o json | jq '[.items[].status.containerStatuses[]?.restartCount] | add'; }
installed_restarts=$(restarts)
pass "1: roles, then migration $version, then 15 ready pods"

echo "== 2: browser =="
( exec_kubectl -n arb port-forward --address 127.0.0.1 pod/postgres-0 "$database_port:5432" ) > "$report/port-forward.log" 2>&1 &
pids+=("$!")
for _ in {1..50}; do
    ! grep -q '^Forwarding' "$report/port-forward.log" || break
    sleep 0.2
done
api_dsn=$(sed -n 's/^POSTGRES_DSN=//p' "$runtime/credentials/api.env" | sed "s/@postgres:5432/@127.0.0.1:$database_port/")
(
    cd qa/channels/browser
    npx tsc -p .
    CHANNELS_WEB_URL=https://arb.localhost:$https_port CHANNELS_BIN=$OLDPWD/build CHANNELS_REPORT=$report \
        CHANNELS_SECRETS=$secrets CHANNELS_CHROMIUM_PATH=$browser_path POSTGRES_DSN=$api_dsn \
        npx playwright test --config playwright.k8s.config.ts
) > "$report/browser.log" 2>&1 || { cat "$report/browser.log"; fail "browser"; }
kill "${pids[@]}"
pids=()
pass "2: a signal in the browser, equal to REST; one stream for 80 s"

echo "== 3: client address =="
# Two clients in the network of the node, as two machines would be.
address=$(docker inspect -f "{{(index .NetworkSettings.Networks \"k3d-$cluster_name\").IPAddress}}" "$node")
for name in a b; do
    clients+=("$cluster_name-client-$name")
    docker run -d --name "$cluster_name-client-$name" --network "k3d-$cluster_name" "$PROBE_IMAGE" sleep 600 > /dev/null
done
# login CLIENT USER [CURL_ARG...] prints the status of a login that must fail.
login() {
    docker exec "$cluster_name-client-$1" curl -sk --max-time 10 -o /dev/null -w '%{http_code}\n' \
        --connect-to "arb.localhost:443:$address:443" -H 'Content-Type: application/json' "${@:3}" \
        --data "{\"username\":\"$2\",\"password\":\"wrong-password-$2\"}" https://arb.localhost/v1/auth/login
}
refused=0
for i in {1..60}; do
    status=$(login a "nobody-$i")
    echo "a $status" >> "$report/logins.txt"
    if [[ $status == 429 ]]; then refused=$((refused + 1)); else refused=0; fi
    # Six in a row: both replicas refuse.
    ((refused < 6)) || break
done
((refused == 6)) || fail "client A was never refused by both replicas"
other=$(login b nobody-b)
echo "b $other" >> "$report/logins.txt"
forged=0
for i in 1 2 3 4; do
    status=$(login a "forged-$i" -H "X-Forwarded-For: 198.51.100.$i")
    echo "a, forged header $status" >> "$report/logins.txt"
    [[ $status != 429 ]] || forged=$((forged + 1))
done
[[ $other == 401 ]] || fail "client B gets $other: it shares the limit of client A"
# The limit allows a new attempt every 12 s, so one of them may get through.
((forged >= 3)) || fail "a forged X-Forwarded-For gets past the limit"
docker rm -f "${clients[@]}" > /dev/null
clients=()
pass "3: client A is refused, client B is not, a forged header does not help"

echo "== 4: network policies =="
check_policies > "$report/policies.txt" 2>&1 || { cat "$report/policies.txt"; fail "network policies"; }
tail -n 1 "$report/policies.txt"
pass "4: only the listed connections work"

# Memory and restarts under the load of three venues, before the stop.
docker exec "$node" crictl stats -o json > "$runtime/stats.json"
jq -r '.stats[] | select(.attributes.labels["io.kubernetes.pod.namespace"] == "arb" and .memory.workingSetBytes.value)
    | select(.attributes.labels["io.kubernetes.pod.name"] | startswith("probe-") | not)
    | [.attributes.labels["io.kubernetes.pod.name"], ((.memory.workingSetBytes.value | tonumber) / 1048576 | round | tostring) + " MiB"] | join(" ")' \
    "$runtime/stats.json" | sort > "$report/memory.txt"
docker stats --no-stream --format 'node {{.MemUsage}}' "$node" >> "$report/memory.txt"
cat "$report/memory.txt"
kubectl -n arb get pods -o json > "$report/pods-before-stop.json"
[[ $(restarts) == "$installed_restarts" ]] || { kubectl -n arb get pods; fail "a container restarted after the installation"; }

echo "== 9: clean stop =="
( exec_kubectl -n arb get pods --watch -o json ) > "$runtime/watch.json" 2> /dev/null &
pids+=("$!")
sleep 2
# The services first, as an engine can release its partitions only while the
# database runs.
mapfile -t deployments < <(kubectl -n arb get deployments -o name | grep -vx deployment.apps/redis)
kubectl -n arb scale "${deployments[@]}" --replicas=0 > /dev/null
kubectl -n arb wait pod -l 'app.kubernetes.io/name in (api,arbitrage-engine,market-data,notifier,frontend)' --for=delete --timeout=90s > /dev/null
held=$(sql 'SELECT count(*) FROM arb.partition_assignments WHERE session IS NOT NULL')
rows=$(sql 'SELECT count(*) FROM arb.partition_assignments')
[[ $rows == 3 && $held == 0 ]] || fail "$held of $rows partition rows are still held"
kubectl -n arb scale deployment/redis statefulset/postgres statefulset/nats statefulset/victoriametrics statefulset/s3 --replicas=0 > /dev/null
kubectl -n arb wait pod -l 'app.kubernetes.io/name in (postgres,redis,nats,victoriametrics,s3)' --for=delete --timeout=150s > /dev/null
sleep 1
kill "${pids[@]}"
pids=()
jq -s -r '[.[] | {name: .metadata.name, app: .metadata.labels["app.kubernetes.io/name"], end: .status.containerStatuses[]?.state.terminated}
        | select(.end and (.app | IN("provision-roles", "migrate") | not))]
    | unique_by(.name) | .[] | "\(.app) \(.name) exit=\(.end.exitCode) \(.end.reason)"' "$runtime/watch.json" > "$report/stop.txt"
cat "$report/stop.txt"
[[ $(wc -l < "$report/stop.txt") == 15 ]] || fail "the end of some pods was not seen"
! grep -q OOMKilled "$report/stop.txt" || fail "a pod ran out of memory"
# The file server of the page ignores SIGTERM and holds nothing.
! grep -v '^frontend ' "$report/stop.txt" | grep -qv ' exit=0 ' || fail "a pod did not stop cleanly"
pass "9: every service and store stopped by itself, all $rows partitions are released"
echo "PASS the scenarios of qa-k8s in $SECONDS s, before the clean-up"
