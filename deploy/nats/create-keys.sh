#!/usr/bin/env bash
# Creates the keys of the NATS users in a credentials directory:
#   deploy/nats/create-keys.sh DIR
# deploy/compose/init-credentials.sh calls it. Call it yourself for a directory
# from before the users existed. It writes
#   nats-users.conf      the public keys and their rights, for the server
#   nats-USER.env        the secret key of a service
#   nats-operator.seed   the same for the program "nats" of the operator
# and refuses a directory that has keys already. Needs Go: nk is the tool of
# the NATS project, in the version of go.mod.
set -euo pipefail
shopt -s inherit_errexit
umask 077
dir=$(realpath -- "${1:?usage: create-keys.sh CREDENTIALS_DIR}")
cd "$(dirname "$0")/../.."
[[ ! -e $dir/nats-users.conf ]] || { echo "create-keys.sh: $dir has keys already" >&2; exit 1; }

users=
# key USER RIGHTS prints a new secret key and adds its public half to $users.
key() {
    local public
    seed=$(go run github.com/nats-io/nkeys/nk -gen user)
    public=$(go run github.com/nats-io/nkeys/nk -inkey /dev/stdin -pubout <<< "$seed")
    users+="    {nkey: $public, permissions: \$$2} # $1"$'\n'
}
for user in market-data:MARKET_DATA_RIGHTS engine:ENGINE_RIGHTS notifier:NOTIFIER_RIGHTS; do
    key "${user%:*}" "${user#*:}"
    printf 'NATS_NKEY_SEED=%s\n' "$seed" > "$dir/nats-${user%:*}.env"
done
key operator OPERATOR_RIGHTS
printf '%s\n' "$seed" > "$dir/nats-operator.seed"
# Last and under another name first, so that a directory with this file is
# complete: the server starts without logins when the file is empty. No secret
# is in it, and the server may run as another user.
cat > "$dir/nats-users.conf.new" << END
include "nats.conf"
authorization {
  users: [
$users  ]
}
END
chmod 0644 "$dir/nats-users.conf.new"
mv -- "$dir/nats-users.conf.new" "$dir/nats-users.conf"
