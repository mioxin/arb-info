#!/usr/bin/env bash
# make helm-check: the guard of the test scripts, then lint, render and
# validate both charts for every values file. Needs no cluster and no Docker.
set -euo pipefail
shopt -s inherit_errexit
cd "$(dirname "$0")/../.."

tools=$(bash qa/k8s/tools.sh)
echo "== guard =="
bash qa/k8s/guard-test.sh "$tools"
bash qa/k8s/images-test.sh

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

echo "== Files and images =="
# The charts take the SQL and the monitoring through symbolic links. A checkout
# without them, or a package that lost them, must not install something else.
same_file() {
    jq -j --arg key "$2" '.[] | select(.kind == "ConfigMap") | .data[$key] // empty' "$1" | cmp - "$3" ||
        die "$2 in the chart is not $3; does the checkout keep symbolic links?"
}
# holds FILE CONFIGMAP NUMBER: it has no more files than those compared.
holds() {
    local count
    count=$(jq --arg name "$2" '[.[] | select(.kind == "ConfigMap" and .metadata.name == $name) | .data | keys[]] | length' "$1")
    [[ $count == "$3" ]] || die "the ConfigMap $2 holds $count files, not $3"
}
compare_files() {
    local stores=$1 services=$2 file
    same_file "$stores" 01-arb-roles.sql migrations/bootstrap/roles.sql
    same_file "$stores" scrape.yaml deploy/monitoring/scrape.yaml
    same_file "$stores" nats.conf deploy/nats/nats.conf
    same_file "$services" provision-roles.sql deploy/compose/provision-roles.sql
    for file in migrations/*.sql; do same_file "$services" "$(basename "$file")" "$file"; done
    holds "$services" database-sql $(($(find migrations -maxdepth 1 -name "*.sql" | wc -l) + 1))
    same_file "$services" blackbox.yaml deploy/monitoring/blackbox.yaml
    for file in deploy/monitoring/{grafana,dashboards}/*; do same_file "$services" "$(basename "$file")" "$file"; done
    holds "$services" grafana "$(find deploy/monitoring/{grafana,dashboards} -type f | wc -l)"
}
compare_files "$work/arb-stores-qa.json" "$work/arb-qa.json"
for chart in arb-stores arb; do
    quiet chart package "deploy/helm/$chart" --destination "$work" > /dev/null
    chart_values "$chart" check
    quiet chart template "$chart" "$work/$chart"-[0-9]*.tgz --kube-version "$kubernetes" \
        -f "deploy/helm/$chart/values-qa.yaml" "${values[@]}" > "$work/packed.yaml"
    json "$work/packed.yaml" "$work/packed-$chart.json"
done
compare_files "$work/packed-arb-stores.json" "$work/packed-arb.json"
echo "PASS the SQL, the monitoring and the rights in NATS are those of the source files"

# Grafana ignores a file in the wrong place, so each must lie where it does in
# Compose.
"$tools/yq" '.services.grafana.volumes[]' deploy/compose/monitoring.yaml | while IFS=: read -r from to _; do
    if [[ -d $from ]]; then find "$from" -type f -printf "%f $to/%f\n"; else echo "$(basename "$from") $to"; fi
done | sort > "$work/compose-files"
jq -r '.[] | select(.kind == "Deployment" and .metadata.name == "grafana") | .spec.template.spec
    | (.containers[0].volumeMounts[] | select(.name == "settings").mountPath) as $mount
    | .volumes[] | select(.name == "settings").configMap.items[] | "\(.key) \($mount)/\(.path)"' "$work/arb-qa.json" | sort > "$work/chart-files"
diff "$work/compose-files" "$work/chart-files" || die "Grafana gets its files in other places than in Compose"
echo "PASS Grafana gets the files of Compose in the same places"

# The vulnerability scan covers the images of Compose, so the charts must use
# the same ones.
"$tools/yq" --no-doc '.services[].image' compose.yaml deploy/compose/monitoring.yaml | grep '@sha256:' | sort -u > "$work/compose-images"
jq -r '.[].spec.template.spec | (.containers, .initContainers)[]?.image' "$work"/{arb-stores,arb}-qa.json | grep '@sha256:' | sort -u > "$work/chart-images"
diff "$work/compose-images" "$work/chart-images" || die "Compose and the charts name different images"
echo "PASS the images are those of Compose"

echo "== Monitoring =="
# What each service expects is the sum of its replicas, or the alert "Service
# down" is wrong.
jq -r '[.[] | select(.kind == "Deployment") | {app: .metadata.name, replicas: .spec.replicas} + (.spec.template | {
        app: .metadata.labels["app.kubernetes.io/name"], expected: (.spec.containers[0].env[]? | select(.name == "EXPECTED_PROCESSES").value)})]
    | group_by(.app)[] | "\(.[0].app) \(map(.replicas) | add) \(map(.expected) | unique | join(","))"' "$work/arb-qa.json" > "$work/processes"
[[ $(awk '$2 == $3' "$work/processes" | cut -d' ' -f1 | paste -sd' ') == "api arbitrage-engine market-data notifier" ]] ||
    { cat "$work/processes" >&2; die "EXPECTED_PROCESSES is not the number of pods"; }
echo "PASS EXPECTED_PROCESSES is the number of pods of each service"
chart_values arb check
quiet chart template arb deploy/helm/arb --kube-version "$kubernetes" --namespace arb \
    -f deploy/helm/arb/values-qa.yaml "${values[@]}" --set monitoring=false > "$work/without.yaml"
json "$work/without.yaml" "$work/without.json"
diff <(jq -S 'map(select(.metadata.name | IN("grafana", "blackbox") | not))' "$work/arb-qa.json") <(jq -S . "$work/without.json") ||
    die "monitoring=false changes more than Grafana and the probe"
echo "PASS monitoring=false leaves out Grafana and the probe, and nothing else changes"

echo "== Outgoing connections =="
# rules DIRECTION FILE... prints the connections between pods that the policies
# allow: client, target, port. outside FILE... prints the outgoing ones to
# everything else: client, peer, port.
# shellcheck disable=SC2016 # the variables are those of jq
policies='
    def names: if . == {} then "*" elif .matchLabels then .matchLabels["app.kubernetes.io/name"]
        elif (.matchExpressions | length) == 1 and .matchExpressions[0].operator == "In" then .matchExpressions[0].values[]
        else error("unknown selector \(tojson)") end;
    def rules($direction): add[] | select(.kind == "NetworkPolicy").spec | . as $spec | (.[$direction] // [])[]
        | {own: ($spec.podSelector | names), peer: ((.to // .from // [{}])[]), port: ((.ports // [{}])[] | "\(.port // "any")/\(.protocol // "TCP")")};
    def inside: (.peer | keys) == ["podSelector"];'
rules() {
    jq -rs --arg direction "$1" "$policies"' rules($direction) | select(inside) | (.peer.podSelector | names) as $peer
        | if $direction == "egress" then "\(.own) \($peer) \(.port)" else "\($peer) \(.own) \(.port)" end' "${@:2}" | sort
}
outside() { jq -rs "$policies"' rules("egress") | select(inside | not) | "\(.own) \(.peer | tojson) \(.port)"' "$@" | sort; }
# wanted_outside GRAFANA_PEER... prints what outside must print: all of these
# pods reach the DNS, and only Grafana reaches more.
wanted_outside() {
    local name peer
    for name in api arbitrage-engine blackbox grafana market-data migrate notifier provision-roles victoriametrics; do
        for peer in "${dns[@]}"; do printf '%s\n' "$name $peer 53/TCP" "$name $peer 53/UDP"; done
    done
    printf 'grafana %s any/TCP\n' "$@"
}
# compare_rules GRAFANA_PEER... FILE FILE
compare_rules() {
    local files=("${@: -2}")
    rules egress "${files[@]}" > "$work/outgoing"
    [[ -s $work/outgoing ]] || die "no rule for outgoing connections was found"
    rules ingress "${files[@]}" | diff "$work/outgoing" - ||
        die "the rules for outgoing (<) and incoming (>) connections allow different ones"
    diff <(wanted_outside "${@:1:$#-2}" | sort) <(outside "${files[@]}") ||
        die "the pods may reach other targets outside of the namespace (>) than they should (<)"
}
private='"10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","100.64.0.0/10","169.254.0.0/16","10.42.0.0/16"'
dns=('{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}')
compare_rules "{\"ipBlock\":{\"cidr\":\"0.0.0.0/0\",\"except\":[$private]}}" "$work"/{arb-stores,arb}-qa.json
echo "PASS $(wc -l < "$work/outgoing") connections between pods, each allowed on both sides; outside only the DNS, and the internet for Grafana"
# The values for other clusters.
dns=('{"ipBlock":{"cidr":"192.0.2.53/32"}}' '{"namespaceSelector":{},"podSelector":{"matchLabels":{"example":"dns"}}}')
for chart in arb-stores arb; do
    chart_values "$chart" check
    values+=(--set-json "dns=[$(IFS=,; echo "${dns[*]}")]")
    [[ $chart != arb ]] || values+=(--set-json 'privateNetworks=["198.51.100.0/24"]' --set-string alertReceiver=10.1.2.3/32)
    quiet chart template "$chart" "deploy/helm/$chart" --kube-version "$kubernetes" --namespace arb \
        -f "deploy/helm/$chart/values-qa.yaml" "${values[@]}" > "$work/other-$chart.yaml"
    conform -skip Middleware "$work/other-$chart.yaml"
    json "$work/other-$chart.yaml" "$work/other-$chart.json"
done
compare_rules "{\"ipBlock\":{\"cidr\":\"0.0.0.0/0\",\"except\":[$private,\"198.51.100.0/24\"]}}" '{"ipBlock":{"cidr":"10.1.2.3/32"}}' \
    "$work"/other-{arb-stores,arb}.json
echo "PASS the same with other values for dns, privateNetworks and alertReceiver"

echo "== Headers =="
# make qa-channels tests the page behind the headers of the chart.
diff <(jq -S '.[] | select(.kind == "Middleware").spec.headers' "$work/arb-qa.json") \
    <("$tools/yq" --output-format=json '.http.middlewares.security-headers.headers' qa/channels/traefik.yml | jq -S .) ||
    die "the chart and qa/channels/traefik.yml set different headers"
echo "PASS the page is tested behind the headers of the chart"

echo "== Secrets =="
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
trap 'rm -rf -- "$work" "$ARB_LOCAL_ENV_DIR"' EXIT
# Every key that a chart asks for exists, and every key is used. The key of the
# probe comes later than the rest: without it there is no Secret for it.
jq -r '.. | objects | (.secretKeyRef // empty | .name + " " + .key),
    (.sources? // empty | .[].secret // empty | .name + " " + .items[].key)' "$work"/{arb-stores,arb}-qa.json | sort -u > "$work/used"
compare_secrets() {
    deploy/helm/create-secrets.sh "$ARB_LOCAL_ENV_DIR" > "$work/secrets.json"
    jq -r '.items[] | .metadata.name + " " + (.data | keys[])' "$work/secrets.json" | sort | diff - "$1" ||
        die "create-secrets.sh and the charts name different keys"
    conform "$work/secrets.json"
}
grep -v '^arb-probe ' "$work/used" > "$work/used-at-first"
compare_secrets "$work/used-at-first"
echo example-key > "$ARB_LOCAL_ENV_DIR/probe/api-key"
compare_secrets "$work/used"
[[ $(jq -r '.items[] | select(.metadata.name == "arb-probe").data["api-key"] | @base64d' "$work/secrets.json") == example-key ]] ||
    die "the Secret arb-probe does not hold the key"
echo "PASS create-secrets.sh makes exactly the keys that the charts use"
# The secret keys of the services and of the operator stay out of the server.
jq -j '.items[] | select(.metadata.name == "arb-nats").data[] | @base64d' "$work/secrets.json" > "$work/nats-users.conf"
cmp "$work/nats-users.conf" "$ARB_LOCAL_ENV_DIR/nats-users.conf" || die "the Secret arb-nats is not nats-users.conf"
! grep -E '\bSU[A-Z2-7]{56}' "$work/nats-users.conf" || die "the Secret arb-nats holds a secret key"
! grep -qF "$(base64 -w 0 < "$ARB_LOCAL_ENV_DIR/nats-operator.seed" | cut -c1-60)" "$work/secrets.json" || die "a Secret holds the key of the operator"
echo "PASS the Secret of NATS holds public keys only"
