# shellcheck shell=bash
# The only way the Kubernetes checks call k3d, kubectl and helm. Sourced from
# the root of the repository.
#
# A mistake here could hit a real cluster, so the caller's settings are never
# used: the tools run with an empty environment, a HOME of their own and one
# kubeconfig file that holds nothing but the test cluster. HOME matters:
# "k3d cluster delete" edits the default kubeconfig, and kubectl reads
# preferences from there. guard-test.sh checks this without a cluster.

K3S_IMAGE=rancher/k3s:v1.36.8-k3s1@sha256:be6b5f16c4979560eb7a6450470bff646e84e7c1f00d6cfc473c6c0894b2a834
K3D_TOOLS_IMAGE=ghcr.io/k3d-io/k3d-tools:5.9.0@sha256:c57abce697e66feeb826922718738fe186b47779312d49d4e51e6fb9b8a6f34d

# cluster_init TOOLS STATE ID names the cluster and its private directory.
cluster_init() {
    [[ $3 =~ ^[a-z0-9]{1,16}$ ]] || { echo "cluster: bad ID: $3" >&2; return 1; }
    cluster_tools=$1 cluster_state=$2 cluster_name=arb-qa-$3 cluster_created=''
    cluster_kubeconfig=$cluster_state/kubeconfig
    mkdir -p "$cluster_state/home"
}

# isolated TOOL ARG... replaces this shell with the tool.
isolated() {
    exec env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME="$cluster_state/home" KUBECONFIG="$cluster_kubeconfig" \
        K3D_IMAGE_TOOLS="$K3D_TOOLS_IMAGE" ${DOCKER_HOST:+DOCKER_HOST="$DOCKER_HOST"} \
        "$cluster_tools/$1" "${@:2}"
}

# check_target fails unless the kubeconfig file names our cluster only.
check_target() {
    local arg view
    for arg in "$@"; do
        case $arg in
        --) break ;;
        --context* | --cluster | --cluster=* | --kubeconfig* | --kube-* | --server | --server=* | --user | --user=* | --token* | -s*)
            echo "cluster: refused: $arg chooses another target" >&2
            return 1
            ;;
        esac
    done
    [[ -f $cluster_kubeconfig ]] || { echo "cluster: refused: no kubeconfig of the test cluster" >&2; return 1; }
    view=$(isolated kubectl config view --kubeconfig "$cluster_kubeconfig" -o json) || return 1
    jq -e --arg name "k3d-$cluster_name" '
        (.contexts | length) == 1 and (.clusters | length) == 1
        and .contexts[0].name == $name and .contexts[0].context.cluster == .clusters[0].name
        and .["current-context"] == $name
        and (.clusters[0].cluster.server | test("^https://127\\.0\\.0\\.1:[0-9]+$"))
        and (.clusters[0].cluster | has("proxy-url") | not)
    ' <<< "$view" > /dev/null || { echo "cluster: refused: the kubeconfig does not name only k3d-$cluster_name on this machine" >&2; return 1; }
}

# In the background, run these as "( exec_kubectl ... ) &", so that the PID is
# that of the tool.
exec_kubectl() {
    check_target "$@" || exit 1
    isolated kubectl --kubeconfig "$cluster_kubeconfig" --context "k3d-$cluster_name" "$@"
}
exec_helm() {
    local arg
    for arg in "$@"; do
        case $arg in
        uninstall | delete | del | un) echo "cluster: refused: only cluster_uninstall removes a release" >&2; exit 1 ;;
        esac
    done
    check_target "$@" || exit 1
    isolated helm --kubeconfig "$cluster_kubeconfig" --kube-context "k3d-$cluster_name" "$@"
}
kubectl() { (exec_kubectl "$@"); }
helm() { (exec_helm "$@"); }

# chart COMMAND ARG... runs the commands of helm that need no cluster.
chart() {
    case $1 in
    lint | template | package) (isolated helm "$@") ;;
    *) echo "cluster: refused: helm $1 is not a chart command" >&2; return 1 ;;
    esac
}

# cluster_create API_PORT HTTPS_PORT starts the cluster on loopback ports.
cluster_create() {
    (isolated k3d cluster create "$cluster_name" --config qa/k8s/k3d.yaml --image "$K3S_IMAGE" \
        --api-port "127.0.0.1:$1" --port "127.0.0.1:$2:443@server:0:direct") || return
    (umask 077 && isolated k3d kubeconfig get "$cluster_name" > "$cluster_kubeconfig") || return
    check_target || return
    cluster_created=$cluster_name
}

# cluster_uninstall RELEASE is the only way to "helm uninstall". A kubeconfig
# is only a file, so besides check_target it wants a cluster that this very
# process created, and behind the address the container of that cluster.
cluster_uninstall() (
    refuse() { echo "cluster: refused: uninstall: $*" >&2; exit 1; }
    [[ $# == 1 && ($1 == arb || $1 == arb-stores) ]] || refuse "only the release arb or arb-stores"
    [[ $cluster_name =~ ^arb-qa-[a-z0-9]{1,16}$ && $cluster_created == "$cluster_name" ]] ||
        refuse "this process did not create the cluster"
    check_target || exit 1
    server=$(isolated kubectl config view --kubeconfig "$cluster_kubeconfig" -o 'jsonpath={.clusters[0].cluster.server}') || exit 1
    docker inspect "k3d-$cluster_name-server-0" 2> /dev/null | jq -e --arg name "$cluster_name" --arg server "$server" '
        .[0] | .Config.Labels["k3d.cluster"] == $name and .Config.Labels["k3d.role"] == "server"
        and .State.Running
        and any(.NetworkSettings.Ports["6443/tcp"][]?; "https://\(.HostIp):\(.HostPort)" == $server)
    ' > /dev/null || refuse "$server is not the container of $cluster_name"
    isolated helm --kubeconfig "$cluster_kubeconfig" --kube-context "k3d-$cluster_name" \
        uninstall "$1" --namespace arb --wait --timeout 3m
)

# cluster_import IMAGE... copies local images into the cluster that this very
# process created. "k3d image import --mode direct" runs the same command in
# the container, but does not show its message when it fails.
cluster_import() (
    [[ $cluster_name =~ ^arb-qa-[a-z0-9]{1,16}$ && $cluster_created == "$cluster_name" ]] ||
        { echo "cluster: refused: import: this process did not create the cluster" >&2; exit 1; }
    set -o pipefail
    docker save "$@" | docker exec -i "k3d-$cluster_name-server-0" ctr image import --all-platforms -
)

# cluster_delete removes this cluster by its name, and nothing else.
cluster_delete() { (isolated k3d cluster delete "$cluster_name"); }
