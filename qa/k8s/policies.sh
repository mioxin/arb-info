# shellcheck shell=bash
# Who can connect to what in the namespace arb. Sourced after cluster.sh.

PROBE_IMAGE=curlimages/curl:8.17.0@sha256:935d9100e9ba842cdb060de42472c7ca90cfe9a7c96e4dacb55e79e560b3ff40
# Every client is the label of a workload, of all that the charts have.
# "stranger" is none of them, and "elsewhere" has the label of market-data in
# another namespace, where no policy limits it.
POLICY_CLIENTS=(stranger elsewhere arbitrage-engine market-data api notifier provision-roles migrate frontend grafana blackbox
    postgres redis nats victoriametrics s3)
# An address for documentation (RFC 5737), added to the node. It stands for the
# internet: it is in none of the private networks.
PUBLIC_ADDRESS=203.0.113.10
# The table of deploy/helm/README.md: a port and the clients it accepts. Each
# of these ports must be found; others that are open must refuse everyone.
POLICY_TABLE=(
    "postgres:5432 arbitrage-engine api notifier provision-roles migrate"
    "redis:6379 arbitrage-engine api"
    "nats:4222 arbitrage-engine market-data notifier"
    "nats:8222 arbitrage-engine market-data notifier api"
    "victoriametrics:8428 market-data grafana"
    "s3:8333 market-data"
    "s3:8888"
    "s3:9333"
    "s3:9340"
    "arbitrage-engine:8080 victoriametrics"
    "market-data:8080 victoriametrics"
    "notifier:8080 victoriametrics"
    "api:8080 victoriametrics blackbox"
    "frontend:8080"
    "blackbox:9115 victoriametrics"
    "grafana:3000"
    # Not ours, and they accept everyone. So only the rules for the outgoing
    # connections of a client can refuse it here.
    "cluster-dns:53 elsewhere arbitrage-engine market-data api notifier provision-roles migrate grafana blackbox victoriametrics"
    "cluster-dns:9153 elsewhere"
    "node:6443 elsewhere"
    "internet:6443 elsewhere grafana"
)

allowed() {
    local row
    for row in "${POLICY_TABLE[@]}"; do
        [[ ${row%% *} != "$2" ]] || { [[ " ${row#* } " == *" $1 "* ]]; return; }
    done
    return 1
}
namespace_of() { [[ $1 == elsewhere ]] && echo arb-elsewhere || echo arb; }

# probe_pod NAME prints a pod with the label of a workload. It is never ready,
# so that no Service sends it traffic.
probe_pod() {
    local label=$1
    [[ $1 != elsewhere ]] || label=market-data
    jq -n --arg name "$1" --arg label "$label" --arg image "$PROBE_IMAGE" '{
        apiVersion: "v1", kind: "Pod",
        metadata: {name: "probe-\($name)", labels: {"app.kubernetes.io/name": $label, "arb-qa/probe": "true"}},
        spec: {
            automountServiceAccountToken: false, terminationGracePeriodSeconds: 0,
            securityContext: {runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: "RuntimeDefault"}},
            containers: [{
                name: "probe", image: $image, command: ["sleep", "3600"],
                readinessProbe: {exec: {command: ["false"]}},
                securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}
            }]
        }
    }'
}

# targets prints "name:port address" for every port that a pod of the
# installation listens on outside loopback, as the kernel of its node sees it.
# A port that a new version opens is therefore checked as well.
targets() {
    local node=k3d-$cluster_name-server-0 pods rows name address id pid sockets ports
    pods=$(kubectl -n arb get pods -l '!arb-qa/probe' --field-selector=status.phase=Running -o json) || return
    rows=$(jq -r '.items[] | [.metadata.labels["app.kubernetes.io/name"], .status.podIP,
        (.status.containerStatuses[0].containerID | sub("containerd://"; ""))] | join(" ")' <<< "$pods") || return
    while read -r name address id; do
        pid=$(docker exec "$node" crictl inspect -o go-template --template '{{.info.pid}}' "$id" < /dev/null) || return
        sockets=$(docker exec "$node" cat "/proc/$pid/net/tcp" "/proc/$pid/net/tcp6" < /dev/null) || return
        ports=$(awk '$4 == "0A" && $2 !~ /^(0100007F|[0-9A-F]{6}7F|00000000000000000000000001000000):/ {sub(/.*:/, "", $2); print $2}' \
            <<< "$sockets" | sort -u)
        [[ -n $ports ]] || { echo "$name at $address has no open port" >&2; return 1; }
        while read -r port; do echo "$name:$((16#$port)) $address"; done <<< "$ports"
    done <<< "$rows"
}

# connects CLIENT ADDRESS PORT ... prints "port address yes|no" for each pair.
connects() {
    local client=$1
    shift
    # shellcheck disable=SC2016 # expanded in the pod
    kubectl -n "$(namespace_of "$client")" exec "probe-$client" -- sh -c '
        while [ $# -gt 0 ]; do
            if nc -z -w 2 "$1" "$2" > /dev/null 2>&1; then echo "$2 $1 yes"; else echo "$2 $1 no"; fi &
            shift 2
        done
        wait' probe "$@"
}

# known_names compares the workloads of the installation, whose jobs have ended
# by now, with the table. A new or renamed one would otherwise go unchecked.
known_names() {
    local name names rc=0
    names=$(kubectl -n arb get pods -l '!arb-qa/probe' -o json | jq -r '.items[].metadata.labels["app.kubernetes.io/name"]' | sort -u) || return
    diff <(printf '%s\n' "${POLICY_CLIENTS[@]}" | grep -vxE 'stranger|elsewhere' | sort) - <<< "$names" ||
        { echo "FAIL POLICY_CLIENTS (<) are not the workloads of the charts (>)"; rc=1; }
    for name in $(cut -d: -f1 <<< "$1" | sort -u); do
        printf '%s\n' "${POLICY_TABLE[@]}" | grep -q "^$name:" || { echo "FAIL $name listens, but has no row in POLICY_TABLE"; rc=1; }
    done
    return "$rc"
}

# check_client CLIENT ADDRESS PORT ... compares what a client reaches with the
# table, prints what is wrong, and uses the array name_of of check_policies.
check_client() {
    local client=$1 deadline=$((SECONDS + 30)) answers port address got target want missing failed=0
    shift
    # A cluster limits a new pod only after a moment. This port refuses every
    # client that has rules. From then on there is no exception.
    if ! allowed "$client" cluster-dns:9153; then
        while [[ $(connects "$client" "$dns" 9153) != *" no" ]] && ((SECONDS < deadline)); do sleep 1; done
    fi
    # The rules of the others learn the address of a new pod with a delay too,
    # so allowed connections may need a moment. A forbidden one never may.
    while :; do
        answers=$(connects "$client" "$@") || return
        [[ $(wc -l <<< "$answers") == "${#name_of[@]}" ]] || { echo "FAIL $client: no answer for some ports"; return 1; }
        missing=0
        while read -r port address got; do
            target=${name_of["$port $address"]}
            want=no
            ! allowed "$client" "$target" || want=yes
            if [[ $got == yes && $want == no ]]; then
                echo "FAIL $client reaches $target"
                failed=1
            elif [[ $got == no && $want == yes ]]; then
                missing=1
                ((SECONDS < deadline)) || { echo "FAIL $client does not reach $target"; failed=1; }
            fi
        done <<< "$answers"
        ((missing && SECONDS < deadline)) || break
        sleep 1
    done
    return "$failed"
}

# check_policies compares every pair of client and target with the table and
# prints the wrong ones.
check_policies() {
    local client target address dns node list=() answers failed=0 checks=() row found
    local -A name_of=()
    node=k3d-$cluster_name-server-0
    kubectl create namespace arb-elsewhere > /dev/null || return
    kubectl -n arb-elsewhere wait serviceaccount/default --for=create --timeout=30s > /dev/null || return
    for client in "${POLICY_CLIENTS[@]}"; do
        probe_pod "$client" | kubectl -n "$(namespace_of "$client")" apply -f - > /dev/null || return
    done
    for client in "${POLICY_CLIENTS[@]}"; do
        kubectl -n "$(namespace_of "$client")" wait pod "probe-$client" --for='jsonpath={.status.containerStatuses[0].started}=true' --timeout=60s > /dev/null || return
    done
    found=$(targets) || { echo "FAIL the open ports are unknown"; return 1; }
    known_names "$found" || failed=1
    dns=$(kubectl -n kube-system get service kube-dns -o jsonpath='{.spec.clusterIP}') || return
    address=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}') || return
    docker exec "$node" ip address add "$PUBLIC_ADDRESS/32" dev lo || return
    found+=$'\n'"cluster-dns:53 $dns"$'\n'"cluster-dns:9153 $dns"$'\n'"node:6443 $address"$'\n'"internet:6443 $PUBLIC_ADDRESS"
    for row in "${POLICY_TABLE[@]}"; do
        grep -q "^${row%% *} " <<< "$found" || { echo "FAIL ${row%% *} was not found, so it was not checked"; failed=1; }
    done
    while read -r target address; do
        name_of["${target##*:} $address"]=$target
        list+=("$address" "${target##*:}")
    done <<< "$found"
    printf '%s\n' "${name_of[@]}" | sort -u | sed 's/^/open: /'
    # The node may always connect. A port that refuses even the node would
    # make a refusal of a pod prove nothing.
    # shellcheck disable=SC2016 # expanded in the node
    answers=$(docker exec "$node" sh -c '
        while [ $# -gt 0 ]; do
            (echo | timeout 3 telnet "$1" "$2" 2>&1 | grep -q "Connected to" && echo "$2 $1") &
            shift 2
        done
        wait' node "${list[@]}") || true
    for target in "${!name_of[@]}"; do
        grep -qxF "$target" <<< "$answers" || { echo "FAIL ${name_of[$target]} does not answer the node"; failed=1; }
    done
    for client in "${POLICY_CLIENTS[@]}"; do
        # Some clients may reach nothing at all, so this shows that their
        # network works: the node may always connect.
        address=$(kubectl -n "$(namespace_of "$client")" get pod "probe-$client" -o jsonpath='{.status.podIP}') || return
        docker exec "$node" ping -c 1 -W 3 "$address" > /dev/null || { echo "FAIL $client has no network"; failed=1; }
        check_client "$client" "${list[@]}" &
        checks+=("$!")
    done
    for client in "${checks[@]}"; do wait "$client" || failed=1; done
    kubectl -n arb delete pod -l arb-qa/probe --wait=true > /dev/null || return
    kubectl delete namespace arb-elsewhere > /dev/null || return
    ((failed == 0)) && echo "$((${#POLICY_CLIENTS[@]} * ${#name_of[@]})) pairs of client and port are as in the table"
}
