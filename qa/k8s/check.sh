#!/usr/bin/env bash
# make helm-check: the guard of the test scripts, then lint, render and
# validate both charts for every values file. Needs no cluster and no Docker.
set -euo pipefail
shopt -s inherit_errexit
cd "$(dirname "$0")/../.."

tools=$(bash qa/k8s/tools.sh)
echo "== guard =="
bash qa/k8s/guard-test.sh "$tools"

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
source qa/k8s/cluster.sh
source qa/k8s/values.sh
cluster_init "$tools" "$work/state" check
kubernetes=$(sed -n 's/^K3S_IMAGE=.*:v\([0-9.]*\)-k3s.*/\1/p' qa/k8s/cluster.sh)
# The commit of the schemas, so that a check does not change by itself.
schemas='https://raw.githubusercontent.com/yannh/kubernetes-json-schema/d1c4696e4196b30341bd6831f1eaead0585ce936/{{ .NormalizedKubernetesVersion }}-standalone{{ .StrictSuffix }}/{{ .ResourceKind }}{{ .KindSuffix }}.json'
mkdir -p build/tools/schemas

die() { echo "helm-check: $*" >&2; exit 1; }
# quiet COMMAND... shows what the command printed only when it fails: Helm
# notes every symbolic link of the charts.
quiet() { "$@" 2> "$work/error" || { cat "$work/error" >&2; return 1; }; }
# conform ARGUMENTS... checks against the schemas. It tries three times: the
# schemas come from the network, and one that fails to load fails the check. A
# real error fails every time; schemas that did load stay in the cache.
conform() {
    local try
    for try in 1 2 3; do
        "$tools/kubeconform" -strict -kubernetes-version "$kubernetes" -cache build/tools/schemas -schema-location "$schemas" "$@" && return
        ((try == 3)) || sleep 5
    done
    return 1
}
json() { "$tools/yq" --output-format=json --indent=0 '.' "$1" | jq -s 'map(select(. != null))' > "$2"; }

# What staging leaves open, with values that only pass the schema.
open_staging() {
    local digest name
    digest=example.invalid/image@sha256:$(printf '%064d' 0)
    case $1 in
    arb-stores) values+=(--set-string "images.nats=$digest" --set-string storage.className=example) ;;
    arb)
        for name in api engine marketData notifier frontend; do
            values+=(--set-string "images.$name=$digest")
        done
        values+=(--set-string ingress.host=example.invalid --set-string ingress.tlsSecret=example
            --set-string ingress.podNetwork=192.0.2.0/24)
        ;;
    esac
}

for chart in arb-stores arb; do
    for file in deploy/helm/"$chart"/values-*.yaml; do
        environment=$(basename "$file" .yaml)
        name=$chart-${environment#values-}
        echo "== $name =="
        chart_values "$chart" check
        if [[ $environment == values-staging ]]; then
            if chart template "$chart" "deploy/helm/$chart" -f "$file" > /dev/null 2> "$work/error"; then
                die "$file renders although its open values are missing"
            fi
            grep -q "values don't meet the specifications of the schema" "$work/error" || { cat "$work/error" >&2; die "$file fails for another reason than its open values"; }
            open_staging "$chart"
        fi
        quiet chart lint "deploy/helm/$chart" --strict --quiet --kube-version "$kubernetes" -f "$file" "${values[@]}"
        quiet chart template "$chart" "deploy/helm/$chart" --kube-version "$kubernetes" --namespace arb \
            -f "$file" "${values[@]}" > "$work/$name.yaml"
        # The kind Middleware belongs to Traefik; make qa-k8s checks it.
        conform -summary -skip Middleware "$work/$name.yaml"
        json "$work/$name.yaml" "$work/$name.json"
        # Settings that every pod needs; the test cluster enforces only some.
        jq -r '
            def problems: .kind + "/" + .metadata.name as $name | .spec.template.spec as $pod
                | ($pod | if .automountServiceAccountToken != false then "has a service account token" else empty end,
                    if .enableServiceLinks != false then "gets variables of other services" else empty end,
                    if .securityContext.runAsNonRoot != true or (.securityContext.runAsUser // 0) == 0 then "may run as root" else empty end,
                    if .securityContext.seccompProfile.type != "RuntimeDefault" then "has no seccomp profile" else empty end,
                    if .terminationGracePeriodSeconds == null and .restartPolicy != "Never" then "has no stop time" else empty end),
                  (($pod.containers + ($pod.initContainers // []))[]
                    | if .securityContext.readOnlyRootFilesystem != true then "can write to its root" else empty end,
                    if .securityContext.allowPrivilegeEscalation != false then "may gain privileges" else empty end,
                    if .securityContext.capabilities.drop != ["ALL"] or .securityContext.capabilities.add != null then "has capabilities" else empty end,
                    if (.resources | .requests.cpu and .requests.memory and .limits.memory | not) then "has no requests or memory limit" else empty end)
                | "\($name) \(.)";
            .[] | select(.spec.template.spec.containers) | problems
        ' "$work/$name.json" > "$work/problems"
        [[ ! -s $work/problems ]] || { cat "$work/problems" >&2; die "$name breaks the rules for pods"; }
        jq -e 'all(.[]; .kind != "Secret")' "$work/$name.json" > /dev/null || die "$name renders a Secret"
        jq -e 'all(.[]; .kind | IN("Service", "NetworkPolicy", "ConfigMap", "StatefulSet", "Deployment", "Job", "Ingress", "Middleware"))' \
            "$work/$name.json" > /dev/null || die "$name renders an unexpected kind, perhaps for the whole cluster"
    done
done

echo "== SQL and images =="
# The charts take the SQL through symbolic links. A checkout without them, or
# a package that lost them, must not install something else.
same_sql() {
    jq -j --arg key "$2" '.[] | select(.kind == "ConfigMap") | .data[$key] // empty' "$1" | cmp - "$3" ||
        die "$2 in the chart is not $3; does the checkout keep symbolic links?"
}
compare_sql() {
    local file count
    same_sql "$1" 01-arb-roles.sql migrations/bootstrap/roles.sql
    same_sql "$2" provision-roles.sql deploy/compose/provision-roles.sql
    for file in migrations/*.sql; do same_sql "$2" "$(basename "$file")" "$file"; done
    count=$(jq '[.[] | select(.metadata.name == "database-sql") | .data | keys[]] | length' "$2")
    [[ $count == $(($(find migrations -maxdepth 1 -name "*.sql" | wc -l) + 1)) ]] || die "the chart holds $count SQL files"
}
compare_sql "$work/arb-stores-qa.json" "$work/arb-qa.json"
for chart in arb-stores arb; do
    quiet chart package "deploy/helm/$chart" --destination "$work" > /dev/null
    chart_values "$chart" check
    quiet chart template "$chart" "$work/$chart"-[0-9]*.tgz --kube-version "$kubernetes" \
        -f "deploy/helm/$chart/values-qa.yaml" "${values[@]}" > "$work/packed.yaml"
    json "$work/packed.yaml" "$work/packed-$chart.json"
done
compare_sql "$work/packed-arb-stores.json" "$work/packed-arb.json"
echo "PASS the SQL is that of the source files"

# The vulnerability scan covers the images of Compose, so the charts must use
# the same ones.
"$tools/yq" '.services[].image' compose.yaml | grep '@sha256:' | sort -u > "$work/compose-images"
jq -r '.[].spec.template.spec | (.containers, .initContainers)[]?.image' "$work"/{arb-stores,arb}-qa.json | grep '@sha256:' | sort -u > "$work/chart-images"
diff "$work/compose-images" "$work/chart-images" || die "compose.yaml and the charts name different images"
echo "PASS the images are those of compose.yaml"

echo "== Secrets =="
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
trap 'rm -rf -- "$work" "$ARB_LOCAL_ENV_DIR"' EXIT
deploy/helm/create-secrets.sh "$ARB_LOCAL_ENV_DIR" > "$work/secrets.json"
# Every key that a chart asks for exists, and every key is used.
jq -r '.items[] | .metadata.name + " " + (.data | keys[])' "$work/secrets.json" | sort > "$work/made"
jq -r '.. | .secretKeyRef? // empty | .name + " " + .key' "$work"/{arb-stores,arb}-qa.json | sort -u > "$work/used"
diff "$work/made" "$work/used" || die "create-secrets.sh and the charts name different keys"
conform "$work/secrets.json"
echo "PASS create-secrets.sh makes exactly the keys that the charts use"
