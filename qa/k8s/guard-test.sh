#!/usr/bin/env bash
# Checks without a cluster that cluster.sh reaches no other one: the caller's
# HOME and KUBECONFIG point to a decoy, a listener that records connections.
set -euo pipefail
cd "$(dirname "$0")/../.."
tools=${1:?usage: guard-test.sh TOOLS_DIR}
work=$(mktemp -d)
listener=
trap '[[ -z $listener ]] || kill "$listener" 2> /dev/null || true; rm -rf -- "$work"' EXIT

python3 -I - "$work" <<'END' &
import pathlib, socket, sys
work = pathlib.Path(sys.argv[1])
server = socket.create_server(("127.0.0.1", 0))
(work / "port.tmp").write_text(str(server.getsockname()[1]))
(work / "port.tmp").rename(work / "port")
while True:
    connection, _ = server.accept()
    with (work / "connections").open("a") as log:
        log.write("connection\n")
    connection.close()
END
listener=$!
for _ in {1..100}; do [[ -f $work/port ]] && break; sleep 0.05; done
port=$(< "$work/port")

# config FILE NAME SERVER [EXTRA_CONTEXT] writes a kubeconfig.
config() {
    jq -n --arg name "$2" --arg server "$3" --arg extra "${4:-}" '{
        apiVersion: "v1", kind: "Config", "current-context": $name,
        clusters: [{name: $name, cluster: {server: $server}}],
        users: [{name: $name, user: {token: "none"}}],
        contexts: ([$name] + (if $extra == "" then [] else [$extra] end)
            | map({name: ., context: {cluster: $name, user: $name}}))
    }' > "$1"
}
decoy=https://127.0.0.1:$port
mkdir -p "$work/caller/.kube"
config "$work/caller/.kube/config" decoy "$decoy"
cp "$work/caller/.kube/config" "$work/caller/kubeconfig"
find "$work/caller" -type f -exec sha256sum {} + > "$work/before"
export HOME=$work/caller KUBECONFIG=$work/caller/kubeconfig HELM_KUBECONTEXT=decoy HELM_KUBEAPISERVER=$decoy

source qa/k8s/cluster.sh
cluster_init "$tools" "$work/state" guard
failed=0
connections() { [[ ! -f $work/connections ]] || wc -l < "$work/connections"; }

# refused NAME COMMAND... wants a refusal by the guard, and no connection.
refused() {
    local name=$1 rc=0
    shift
    "$@" > "$work/out" 2>&1 || rc=$?
    if ((rc != 0)) && grep -q '^cluster: refused' "$work/out" && [[ -z $(connections) ]]; then
        echo "PASS refused: $name"
    else
        echo "FAIL not refused: $name (exit $rc)"
        cat "$work/out"
        failed=1
    fi
}
both() {
    refused "$1, kubectl" kubectl get pods "${@:2}"
    refused "$1, helm" helm list "${@:2}"
}
refused "command for a cluster, chart" chart list
own=$work/state/kubeconfig
both "no kubeconfig of our own"
config "$own" decoy "$decoy"
both "foreign context"
config "$own" k3d-arb-qa-guard "$decoy" other
both "two contexts"
config "$own" k3d-arb-qa-guard "https://192.0.2.1:6443"
both "server on another machine"
config "$own" k3d-arb-qa-guard "$decoy"
refused "context flag, kubectl" kubectl get pods --context decoy
refused "server flag, kubectl" kubectl get pods -s "$decoy"
refused "attached server flag, kubectl" kubectl get pods "-s$decoy"
refused "kubeconfig flag, helm" helm list --kubeconfig="$KUBECONFIG"
refused "context flag, helm" helm list --kube-context decoy

# k3d has no option for a kubeconfig, so the environment alone protects the
# caller's file. A stand-in for the tools prints the environment it gets.
mkdir "$work/fake"
printf '#!/bin/sh\nexec env\n' > "$work/fake/k3d"
chmod +x "$work/fake/k3d"
cp "$work/fake/k3d" "$work/fake/helm"
{
    echo "HOME=$work/state/home"
    echo "K3D_IMAGE_TOOLS=$K3D_TOOLS_IMAGE"
    echo "KUBECONFIG=$own"
    echo "PATH=/usr/sbin:/usr/bin:/sbin:/bin"
    [[ -z ${DOCKER_HOST:-} ]] || echo "DOCKER_HOST=$DOCKER_HOST"
} | sort > "$work/wanted"
# only_ours NAME COMMAND... wants exactly the variables of cluster.sh; the
# shell of the stand-in adds the three that are left out.
only_ours() {
    "${@:2}" | grep -vE '^(PWD|SHLVL|_)=' | sort > "$work/environment"
    if diff "$work/wanted" "$work/environment"; then
        echo "PASS only our environment: $1"
    else
        echo "FAIL the caller's environment reaches $1"
        failed=1
    fi
}
cluster_init "$work/fake" "$work/state" guard
only_ours k3d cluster_delete
only_ours helm chart lint
cluster_init "$tools" "$work/state" guard

[[ -z $(connections) ]] || { echo "FAIL something connected to the decoy"; failed=1; }
if sha256sum --check --quiet "$work/before" && [[ $(find "$work/caller" -type f | wc -l) == 2 ]]; then
    echo "PASS the caller's files are unchanged"
else
    echo "FAIL the caller's files changed"
    failed=1
fi

# The listener works: the right context does reach it.
kubectl get pods --request-timeout=2s > /dev/null 2>&1 || true
if [[ -n $(connections) ]]; then echo "PASS the listener notices a connection"; else echo "FAIL the listener is deaf"; failed=1; fi

# Nothing calls the tools past the guard.
if grep -nE '(^|[^_[:alnum:]])((command|exec|env|sudo) +(kubectl|helm|k3d)|(tools|bin)/(kubectl|helm|k3d))\b' qa/k8s/*.sh | grep -v '^qa/k8s/\(guard-test\|tools\)\.sh'; then
    echo "FAIL direct calls of the tools"
    failed=1
fi
exit "$failed"
