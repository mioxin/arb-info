#!/usr/bin/env bash
# Regenerates the typed PostgreSQL access code from migrations/ and
# db/queries/ with the digest-pinned sqlc image given as $1.
set -euo pipefail
cd "$(dirname "$0")/.."
image=${1:?sqlc image reference required}
docker run --rm --user "$(id -u):$(id -g)" --volume "$PWD:/src" --workdir /src "$image" generate
