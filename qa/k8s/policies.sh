# shellcheck shell=bash
# Who can connect to what in the namespace arb. Sourced after cluster.sh.

PROBE_IMAGE=curlimages/curl:8.17.0@sha256:935d9100e9ba842cdb060de42472c7ca90cfe9a7c96e4dacb55e79e560b3ff40
POLICY_CLIENTS=(stranger arbitrage-engine market-data api notifier provision-roles migrate frontend)

# allowed CLIENT TARGET is the table of deploy/helm/README.md.
allowed() {
    case $2:$1 in
    postgres:5432:arbitrage-engine | postgres:5432:api | postgres:5432:notifier) ;;
    postgres:5432:provision-roles | postgres:5432:migrate) ;;
    redis:6379:arbitrage-engine | redis:6379:api) ;;
    nats:4222:arbitrage-engine | nats:4222:market-data | nats:4222:notifier) ;;
    nats:8222:arbitrage-engine | nats:8222:market-data | nats:8222:notifier | nats:8222:api) ;;
    victoriametrics:8428:market-data | s3:8333:market-data) ;;
    *) return 1 ;;
    esac
}

# probe_pod NAME prints a pod with the label of a workload. It is never ready,
# so that no Service sends it traffic.
probe_pod() {
    jq -n --arg name "$1" --arg image "$PROBE_IMAGE" '{
        apiVersion: "v1", kind: "Pod",
        metadata: {name: "probe-\($name)", labels: {"app.kubernetes.io/name": $name, "arb-qa/probe": "true"}},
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
    local node=k3d-$cluster_name-server-0 pods name address id pid port
    pods=$(kubectl -n arb get pods -l '!arb-qa/probe' --field-selector=status.phase=Running -o json) || return
    while read -r name address id; do
        pid=$(docker exec "$node" crictl inspect -o go-template --template '{{.info.pid}}' "$id") || return
        while read -r port; do
            echo "$name:$port $address"
        done < <(docker exec "$node" cat "/proc/$pid/net/tcp" "/proc/$pid/net/tcp6" |
            awk '$4 == "0A" && $2 !~ /^(0100007F|[0-9A-F]{6}7F|00000000000000000000000001000000):/ {sub(/.*:/, "", $2); print $2}' |
            sort -u | while read -r hex; do echo $((16#$hex)); done)
    done < <(jq -r '.items[] | [.metadata.labels["app.kubernetes.io/name"], .status.podIP,
        (.status.containerStatuses[0].containerID | sub("containerd://"; ""))] | join(" ")' <<< "$pods" | sort -u)
}

# connects CLIENT ADDRESS PORT ... prints "port address yes|no" for each pair.
connects() {
    local client=$1
    shift
    # shellcheck disable=SC2016 # expanded in the pod
    kubectl -n arb exec "probe-$client" -- sh -c '
        while [ $# -gt 0 ]; do
            if nc -z -w 2 "$1" "$2" > /dev/null 2>&1; then echo "$2 $1 yes"; else echo "$2 $1 no"; fi &
            shift 2
        done
        wait' probe "$@"
}

# check_policies compares every pair of client and target with the table and
# prints the wrong ones.
check_policies() {
    local client target address list=() answers port got want failed=0 checked=0 deadline
    local -A name_of=()
    for client in "${POLICY_CLIENTS[@]}"; do
        probe_pod "$client" | kubectl -n arb apply -f - > /dev/null || return
    done
    for client in "${POLICY_CLIENTS[@]}"; do
        kubectl -n arb wait pod "probe-$client" --for='jsonpath={.status.containerStatuses[0].started}=true' --timeout=60s > /dev/null || return
    done
    while read -r target address; do
        name_of["${target##*:} $address"]=$target
        list+=("$address" "${target##*:}")
    done < <(targets)
    ((${#name_of[@]} >= 15)) || { echo "FAIL only ${#name_of[@]} open ports found"; return 1; }
    printf '%s\n' "${name_of[@]}" | sort -u | sed 's/^/open: /'
    # The node may always connect. A port that refuses even the node would
    # make a refusal of a pod prove nothing.
    # shellcheck disable=SC2016 # expanded in the node
    answers=$(docker exec "k3d-$cluster_name-server-0" sh -c '
        while [ $# -gt 0 ]; do
            (echo | timeout 3 telnet "$1" "$2" 2>&1 | grep -q "Connected to" && echo "$2 $1") &
            shift 2
        done
        wait' node "${list[@]}") || true
    for target in "${!name_of[@]}"; do
        grep -qxF "$target" <<< "$answers" || { echo "FAIL ${name_of[$target]} does not answer the node"; failed=1; }
    done
    for client in "${POLICY_CLIENTS[@]}"; do
        # The policy controller learns the address of a new pod with a delay,
        # so allowed connections may need a moment. A forbidden one never may.
        deadline=$((SECONDS + 30))
        while :; do
            answers=$(connects "$client" "${list[@]}") || return
            [[ $(wc -l <<< "$answers") == "${#name_of[@]}" ]] || { echo "FAIL $client: no answer for some ports"; return 1; }
            local missing=0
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
        checked=$((checked + ${#name_of[@]}))
    done
    kubectl -n arb delete pod -l arb-qa/probe --wait=true > /dev/null || return
    ((failed == 0)) && echo "$checked pairs of client and port are as in the table"
}
