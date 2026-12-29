#!/usr/bin/env bash
# make qa-k8s: installs the charts of deploy/helm on a throwaway k3d cluster
# and checks them from outside. cluster.sh makes sure that no other cluster is
# touched.
set -euo pipefail
shopt -s inherit_errexit
# Numbers with a point, whatever the language of the machine.
export LC_ALL=C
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
source qa/metrics.sh
source qa/nats.sh
source qa/k8s/cluster.sh
source qa/k8s/values.sh
source qa/k8s/images.sh
source qa/k8s/policies.sh
source qa/k8s/observe.sh
source qa/k8s/lifecycle.sh
tag=qa$$
next=${tag}next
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
    # A build that is cut off could still leave an image.
    [[ -z ${build_pid:-} ]] || wait "$build_pid"
    # Everything in the background, also downloads and the policy check.
    for pid in $(jobs -p); do kill "$pid"; done 2> /dev/null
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
    # Only those that exist: the build may have ended early.
    docker image ls --filter "reference=arb-qa.invalid/*:$tag" --filter "reference=arb-qa.invalid/*:$next" \
        --format '{{.Repository}}:{{.Tag}}' | xargs -r docker image rm > /dev/null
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
    local name=$1 attempt log
    log=download-${name//[^a-zA-Z0-9.-]/_}.log
    shift
    for attempt in 1 2 3; do
        "$@" >> "$report/$log" 2>&1 && return 0
        echo "download of $name failed, attempt $attempt of 3" >> "$report/$log"
        ((attempt == 3)) || sleep $((attempt * 15))
    done
    if tail -n 20 "$report/$log" | grep -qiE 'toomanyrequests|429 Too Many Requests|rate limit'; then
        echo "RATE LIMIT: the registry refuses $name for now. The charts were not tested."
    else
        echo "DOWNLOAD FAILED: $name; see $log. The charts were not tested."
    fi
    return 1
}
# host_image IMAGE downloads an image to this machine unless it is here.
host_image() { docker image inspect "$1" > /dev/null 2>&1 || retry "$1" docker pull --quiet "$1"; }

sql() { kubectl -n arb exec postgres-0 -- psql -X -A -t -v ON_ERROR_STOP=1 -h /var/run/postgresql -U arb -d arb -c "$1"; }

echo "== build and cluster =="
tools=$(bash qa/k8s/tools.sh)
cluster_init "$tools" "$runtime/cluster" "$tag"
browser_path=$(command -v google-chrome || command -v chromium || true)
services=(api arbitrage-engine market-data notifier)
for name in "${services[@]}" frontend nats; do images+=("arb-qa.invalid/$name:$tag" "arb-qa.invalid/$name:$next"); done
# image NAME CONTEXT [ARG...] builds a local image. The second name is the
# "next version": the same content, but Kubernetes replaces the pods.
image() {
    retry "the base of $1, or its build" docker build --quiet --tag "arb-qa.invalid/$1:$tag" \
        --tag "arb-qa.invalid/$1:$next" "${@:3}" "$2"
}
# In the background, while the cluster starts and downloads its images.
build() {
    CGO_ENABLED=0 go build -trimpath -o build/ "${services[@]/#/./cmd/}" ./cmd/accessctl ./docs/api/examples/wsclient
    (cd frontend && npm ci --ignore-scripts && npm run build) > "$report/frontend.log" 2>&1
    (cd qa/channels/browser && npm ci --ignore-scripts) > "$report/browser-install.log" 2>&1
    if [[ -z $browser_path ]]; then
        (cd qa/channels/browser && npx playwright install chromium) >> "$report/browser-install.log" 2>&1
    fi
    for name in "${services[@]}"; do image "$name" . --build-arg "SERVICE=$name"; done
    image frontend frontend
    image nats deploy/nats
}
build &
build_pid=$!
for name in "$K3S_IMAGE" "$K3D_TOOLS_IMAGE" "$PROBE_IMAGE"; do host_image "$name"; done
api_port='' https_port='' database_port='' grafana_port=''
take_ports api_port https_port database_port grafana_port
# Otherwise the clean-up would remove what another run made.
[[ -z $(docker ps -aq --filter "label=k3d.cluster=$cluster_name") ]] || fail "a cluster $cluster_name exists already"
created=1
cluster_create "$api_port" "$https_port" > "$report/create.log" 2>&1
pass "cluster k3d-$cluster_name"
node=k3d-$cluster_name-server-0
address=$(docker inspect -f "{{(index .NetworkSettings.Networks \"k3d-$cluster_name\").IPAddress}}" "$node")
load_system_images &
# pull CHART downloads the published images of a chart into the cluster. This
# comes before the installation, so that a slow registry does not look like a
# failed one. wait_for_images CHART waits for them.
#
# All downloads share one line, so they start in the order in which they are
# needed: first k3s loads its own images, without which there are no volumes,
# while the local images are copied; then those of the stores; then those of
# the services, while the stores are installed. Grafana comes last: it is the
# largest, and only its own pod waits for it.
declare -A pulls=()
pull() {
    local name
    chart_values "$1" "$tag"
    chart template "$1" "deploy/helm/$1" -f "deploy/helm/$1/values-qa.yaml" "${values[@]}" 2> /dev/null |
        "$tools/yq" --no-doc '.spec.template.spec.containers[].image' | grep '@sha256:' | sort -u > "$report/images-$1.txt"
    [[ $1 != arb ]] || echo "$PROBE_IMAGE" >> "$report/images-$1.txt"
    while read -r name; do
        # Both charts use PostgreSQL.
        [[ $1 != arb ]] || ! grep -qxF "$name" "$report/images-arb-stores.txt" || continue
        [[ $name != grafana/grafana:* ]] || { grafana_image=$name; continue; }
        fetch "$name" &
        pulls[$1]+=" $!"
    done < "$report/images-$1.txt"
}
wait_for_images() {
    local pid
    for pid in ${pulls[$1]}; do wait "$pid"; done
}
# The kubelet downloads one image after the other. The small one with which k3s
# creates a volume would wait behind that of Traefik, and the stores with it.
volume_image() {
    docker exec "$node" sed -n 's/^ *image: "\{0,1\}\([^"]*busybox:[^"]*\)"\{0,1\}$/\1/p' \
        /var/lib/rancher/k3s/server/manifests/local-storage.yaml 2> /dev/null | sed 's/^%{SYSTEM_DEFAULT_REGISTRY}%//' | grep .
}
for _ in {1..30}; do helper=$(volume_image) && break; sleep 1; done
[[ -n $helper ]] || fail "the image that creates volumes is not in the manifest of k3s"
fetch "docker.io/$helper" &
helper_pull=$!
wait "$build_pid" || fail "build"
pass "build"
retry "local images into the cluster" cluster_import "${images[@]}"
wait "$helper_pull"
pass "local images in the cluster"
pull arb-stores

echo "== 1: first install =="
(umask 077 && mv "$(deploy/compose/init-credentials.sh)" "$runtime/credentials")
# note_credentials DIR adds the credentials to those the leak scan looks for.
note_credentials() {
    grep -hE '_PASSWORD=|_KEY=' "$1"/{postgres,s3,grafana}.env | sed 's/=/ /' >> "$secrets"
    nats_seeds "$1" >> "$secrets"
}
note_credentials "$runtime/credentials"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj /CN=arb.localhost \
    -addext subjectAltName=DNS:arb.localhost -keyout "$runtime/tls.key" -out "$runtime/tls.crt" 2> /dev/null
# "restricted" refuses every pod that could run as root or gain rights.
kubectl create namespace arb > /dev/null
kubectl label namespace arb pod-security.kubernetes.io/enforce=restricted > /dev/null
deploy/helm/create-secrets.sh "$runtime/credentials" | kubectl -n arb apply --server-side -f - > "$report/secrets.log"
kubectl -n arb create secret tls arb-tls --cert "$runtime/tls.crt" --key "$runtime/tls.key" >> "$report/secrets.log"
since=$(now)
wait_for_images arb-stores
pass "images of arb-stores in the cluster"
pull arb
must install-arb-stores deploy arb-stores "$tag" deploy/helm/arb-stores
pass "install of arb-stores"
wait_for_images arb
pass "images of arb in the cluster"
fetch "$grafana_image" &
grafana_pull=$!
# The chart has a Middleware, whose kind k3s installs on its own time.
for condition in create condition=Established; do
    kubectl wait crd/middlewares.traefik.io --for="$condition" --timeout=120s > /dev/null
done
# Without waiting for all pods: the services must run before Grafana does.
must install-arb deploy arb "$tag" deploy/helm/arb --wait=hookOnly
mapfile -t deployments < <(kubectl -n arb get deployments -o name | grep -vxE 'deployment.apps/(redis|grafana)')
for name in "${deployments[@]}"; do
    must "rollout-${name##*/}" kubectl -n arb rollout status "$name" --timeout=2m
done
pass "install of arb"
kubectl -n kube-system rollout status deployment/traefik --timeout=120s > /dev/null
# Another pod, svclb-traefik, opens the port on the node, and its image may
# still be on its way. Any status ends the wait: a page that answers with an
# error is for the scenarios to find.
port_deadline=$((SECONDS + 120))
while [[ $(ask /) == 000 ]]; do
    ((SECONDS < port_deadline)) ||
        fail "no answer from the ingress within 120 s; see svclb-traefik, which opens its port, in pods.txt and events.txt"
    sleep 1
done
pass "the ingress answers"
version=$(find migrations -maxdepth 1 -name '*.sql' -printf '%f\n' | sort | tail -n 1 | sed 's/_.*//; s/^0*//')
check_installation "$since" "$tag" "$version" grafana
pass "1: roles, then migration $version, then all pods but Grafana ready without a restart"

echo "== 2: browser, 4: network policies =="
# At the same time, because the browser mostly waits. Only pods come and go
# meanwhile: a new container on this machine would disturb the browser. The
# "||" keeps "set -e" out of check_policies, which handles its errors itself.
{
    {
        kubectl -n arb rollout status deployment/grafana --timeout=4m && check_policies
    } > "$report/policies.txt" 2>&1 || exit 1
} &
policies=$!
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
wait "$grafana_pull" || fail "the image of Grafana"
echo "$(grep -c '^copy ' "$report/images.txt") of $(wc -l < "$report/images.txt") images came from the copies of an earlier run (${image_cache:-switched off})"
wait "$policies" || { cat "$report/policies.txt"; fail "Grafana did not start, or the network policies are wrong"; }
tail -n 1 "$report/policies.txt"
check_pods "$tag"
pass "4: only the listed connections work, and all $PODS pods are ready"

echo "== 3: client address =="
# Two clients in the network of the node, as two machines would be.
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
# The ingress of the chart must not lead to the metrics. The API server of
# the cluster may read them, as it runs on the node.
kubectl get --raw /api/v1/namespaces/arb/services/api:8080/proxy/metrics > "$report/metrics-api.txt" ||
    fail "the metrics of the API cannot be read in the cluster"
metrics_are_closed "$report" "$report/metrics-api.txt" https://arb.localhost docker exec "$cluster_name-client-a" \
    curl -sk --max-time 10 --connect-to "arb.localhost:443:$address:443" || fail "the metrics are not closed"
docker rm -f "${clients[@]}" > /dev/null
clients=()
pass "3: client A is refused, client B is not, a forged header does not help, the metrics are closed"

# Memory and restarts under the load of three venues, before the stop.
docker exec "$node" crictl stats -o json > "$runtime/stats.json"
jq -r '.stats[] | select(.attributes.labels["io.kubernetes.pod.namespace"] == "arb" and .memory.workingSetBytes.value)
    | select(.attributes.labels["io.kubernetes.pod.name"] | startswith("probe-") | not)
    | [.attributes.labels["io.kubernetes.pod.name"], ((.memory.workingSetBytes.value | tonumber) / 1048576 | round | tostring) + " MiB"] | join(" ")' \
    "$runtime/stats.json" | sort > "$report/memory.txt"
docker stats --no-stream --format 'node {{.MemUsage}}' "$node" >> "$report/memory.txt"
cat "$report/memory.txt"
kubectl -n arb get pods -o json > "$report/pods-before-stop.json"
no_restarts
add_the_probe_key

echo "== 5: upgrade =="
upgrade_with_a_migration
pass "5: both jobs ran, no request failed twice, the data is the same"
echo "== 6: broken migration =="
broken_migration
pass "6: Helm shows the error, the services go on, the corrected upgrade works"
echo "== 7: rollbacks =="
roll_back_the_services
pass "7a: the previous services on the newer database"
migrate_down
pass "7b: the database back at version $version"
roll_back_a_store
pass "7c: PostgreSQL back after an upgrade to a missing image"
nats_refuses_nobody
echo "== 10: new passwords =="
change_the_passwords
pass "10: only the new passwords and the new archive key work, the archive is complete, the monitoring sees all"
echo "== 8: uninstall, install again =="
reinstall
pass "8: the volumes stayed, the account and the data are the same"

echo "== 9: clean stop =="
( exec_kubectl -n arb get pods --watch -o json ) > "$runtime/watch.json" 2> /dev/null &
pids+=("$!")
sleep 2
# The services first, as an engine can release its partitions only while the
# database runs.
mapfile -t deployments < <(kubectl -n arb get deployments -o name | grep -vx deployment.apps/redis)
kubectl -n arb scale "${deployments[@]}" --replicas=0 > /dev/null
kubectl -n arb wait pod -l "$SERVICES" --for=delete --timeout=90s > /dev/null
held=$(sql 'SELECT count(*) FROM arb.partition_assignments WHERE session IS NOT NULL')
rows=$(sql 'SELECT count(*) FROM arb.partition_assignments')
[[ $rows == 3 && $held == 0 ]] || fail "$held of $rows partition rows are still held"
kubectl -n arb scale deployment/redis statefulset/postgres statefulset/nats statefulset/victoriametrics statefulset/s3 --replicas=0 > /dev/null
kubectl -n arb wait pod -l "$STORES" --for=delete --timeout=150s > /dev/null
sleep 1
kill "${pids[@]}"
pids=()
jq -s -r '[.[] | {name: .metadata.name, app: .metadata.labels["app.kubernetes.io/name"], end: .status.containerStatuses[]?.state.terminated}
        | select(.end and (.app | IN("provision-roles", "migrate") | not))]
    | unique_by(.name) | .[] | "\(.app) \(.name) exit=\(.end.exitCode) \(.end.reason)"' "$runtime/watch.json" > "$report/stop.txt"
cat "$report/stop.txt"
[[ $(wc -l < "$report/stop.txt") == "$PODS" ]] || fail "the end of some pods was not seen"
! grep -q OOMKilled "$report/stop.txt" || fail "a pod ran out of memory"
# The file server of the page ignores SIGTERM and holds nothing.
! grep -v '^frontend ' "$report/stop.txt" | grep -qv ' exit=0 ' || fail "a pod did not stop cleanly"
pass "9: every service and store stopped by itself, all $rows partitions are released"
echo "PASS the scenarios of qa-k8s in $SECONDS s, before the clean-up"
save_copies || echo "NOTE: the images were not saved for the next run; see image-copies.log"
