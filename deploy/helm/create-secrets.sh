#!/usr/bin/env bash
# Prints the Secrets of the charts as one JSON list, made from the directory
# that deploy/compose/init-credentials.sh created. It contacts no cluster; the
# caller chooses one:
#   deploy/helm/create-secrets.sh DIR |
#       kubectl --context CONTEXT --namespace NAMESPACE apply --server-side -f -
# With OLD_DIR as a second argument NATS accepts the keys of both directories,
# for "Change the passwords" in README.md.
# operator.env and nats-operator.seed are left out: no service may have them.
# The passwords of the operator and the superuser are in arb-postgres, for the
# job that sets them.
set -euo pipefail
shopt -s inherit_errexit
dir=${1:?usage: create-secrets.sh CREDENTIALS_DIR [OLD_CREDENTIALS_DIR]}
old=${2:-}
[[ ! -t 1 ]] || { echo "create-secrets.sh: the output holds secrets; pipe it to kubectl" >&2; exit 1; }

# secret NAME FILE... turns lines KEY=VALUE into a Secret.
secret() {
    local name=$1 file
    shift
    for file in "$@"; do
        [[ -s $dir/$file ]] || { echo "create-secrets.sh: $dir/$file is missing or empty" >&2; return 1; }
    done
    jq -R -n --arg name "$name" '{
        apiVersion: "v1", kind: "Secret", metadata: {name: $name},
        data: [inputs | select(. != "") | capture("^(?<key>[A-Z_]+)=(?<value>.+)$") // error("a line is not KEY=VALUE")
            | {key, value: (.value | @base64)}] | from_entries
    }' "${@/#/$dir/}"
}

# probe_key turns the API key of the probe, a file with nothing else, into a
# Secret. It exists only after the first login, so it may be missing.
probe_key() {
    [[ -s $dir/probe/api-key ]] || { echo "create-secrets.sh: no key in $dir/probe/api-key yet, so arb-probe is left out" >&2; return 0; }
    jq -R -s '{apiVersion: "v1", kind: "Secret", metadata: {name: "arb-probe"}, data: {"api-key": (rtrimstr("\n") | @base64)}}' \
        "$dir/probe/api-key"
}

# In variables first, so that an error leaves no half-written output.
list=$(
    secret arb-postgres postgres.env
    secret arb-migrate migrate.env
    secret arb-engine database.env nats-engine.env
    secret arb-market-data nats-market-data.env
    secret arb-api api.env
    secret arb-notifier notifier.env nats-notifier.env
    secret arb-s3 s3.env
    secret arb-grafana grafana.env
    "$(dirname "$0")/nats-secret.sh" "$dir" "$old"
    probe_key
)
jq -s '{apiVersion: "v1", kind: "List", items: .}' <<< "$list"
