#!/usr/bin/env bash
# Prints the Secret arb-nats: the public keys of a credentials directory, with
# the rights of each. With the directory of the old keys as well, the server
# accepts both, which is the first step of "Change the passwords" in README.md:
#   deploy/helm/nats-secret.sh DIR [OLD_DIR]
# It contacts no cluster, and there is no secret key in it.
set -euo pipefail
shopt -s inherit_errexit
file=${1:?usage: nats-secret.sh CREDENTIALS_DIR [OLD_CREDENTIALS_DIR]}/nats-users.conf
[[ -s $file ]] || { echo "nats-secret.sh: $file is missing; deploy/nats/create-keys.sh makes it" >&2; exit 1; }
users=$(< "$file")
if [[ -n ${2:-} ]]; then
    old=$(grep '{nkey: ' "$2/nats-users.conf") || { echo "nats-secret.sh: no keys in $2/nats-users.conf" >&2; exit 1; }
    users=${users/$'\n  users: [\n'/$'\n  users: [\n'"$old"$'\n'}
    [[ $users == *"$old"* ]] || { echo "nats-secret.sh: $file has no list of users" >&2; exit 1; }
fi
jq -n --arg users "$users" '{
    apiVersion: "v1", kind: "Secret", metadata: {name: "arb-nats"},
    data: {"nats-users.conf": ($users + "\n" | @base64)}
}'
