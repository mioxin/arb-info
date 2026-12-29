# shellcheck shell=bash
# The users of NATS in the stacks of the acceptance. Sourced from the root of
# the repository.

# nats_keys DIR creates the keys of the shipped users in DIR and adds the user
# "verifier" for the test programs, which may do everything. It exists only
# here. The Compose files mount the result, the test programs read the keys.
nats_keys() {
    local seed public
    export QA_NATS_KEYS=$1
    deploy/nats/create-keys.sh "$1"
    seed=$(go run github.com/nats-io/nkeys/nk -gen user)
    public=$(go run github.com/nats-io/nkeys/nk -inkey /dev/stdin -pubout <<< "$seed")
    (umask 077 && printf 'NATS_NKEY_SEED=%s\n' "$seed" > "$1/nats-verifier.env")
    sed -i "s/^  users: \[\$/&\n    {nkey: $public, permissions: {publish: \">\", subscribe: \">\"}} # verifier/" "$1/nats-users.conf"
    grep -q '# verifier$' "$1/nats-users.conf"
}

# nats_seeds DIR prints the secret keys for a leak scan (qa/channels/scan.sh).
nats_seeds() { sed -n 's/^NATS_NKEY_SEED=/nats-key /p; s/^SU/nats-key SU/p' "$1"/nats-*.{env,seed}; }

# nats_refusals COMPOSE... prints how many messages, subscriptions and logins
# the server has refused. A log without its start proves nothing.
nats_refusals() {
    local log
    log=$("$@" logs --no-color nats)
    grep -q 'Server is ready' <<< "$log" || { echo "the log of NATS is not complete" >&2; return 1; }
    grep -cE 'Violation|authentication error' <<< "$log" || true
}

# nats_refused_only COUNT COMPOSE... fails when the server refused more than
# the COUNT that a test wanted: a service lacks a right, or uses one that it
# should not need.
nats_refused_only() {
    local refused want=$1
    shift
    refused=$(nats_refusals "$@") || { echo "FAIL NATS refusals"; return 1; }
    [[ $refused == "$want" ]] && return
    echo "FAIL NATS refused $refused calls, not $want:"
    "$@" logs --no-color nats | grep -E 'Violation|authentication error' | tail -n 20
    return 1
}
