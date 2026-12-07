#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."

# Check before creating evidence or build output; never record status paths.
revision=$(git rev-parse --verify HEAD)
status=$(git status --porcelain=v1 --untracked-files=all --ignore-submodules=none)
source_state=clean
if [[ -n $status ]]; then
    source_state=dirty
fi
evidence_mode=non-acceptance
if [[ ${SMOKE_REQUIRE_CLEAN:-0} == 1 && $source_state == clean ]]; then
    evidence_mode=acceptance
fi

root=${SMOKE_EVIDENCE:-.omo/evidence/qa-smoke}
mkdir -p "$root"
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
trap 'printf "%s\n" "$?" > "$report/exit-code.txt"' EXIT
printf '%s\n' "$revision" > "$report/revision.txt"
printf 'source=%s\nmode=%s\n' "$source_state" "$evidence_mode" > "$report/source.txt"
printf 'Smoke evidence (%s, %s source): %s\n' "$evidence_mode" "$source_state" "$report"
if [[ ${SMOKE_REQUIRE_CLEAN:-0} == 1 && $source_state == dirty ]]; then
    echo "Acceptance smoke requires a clean source checkout" >&2
    exit 1
fi

go version | tee "$report/go-version.txt"
test "$(go env GOVERSION)" = "go$(awk '$1 == "go" {print $2}' go.mod)"
go mod graph > "$report/go-modules.txt"
go list -deps ./cmd/... > "$report/go-packages.txt"
go test ./... | tee "$report/go-test.log"
CGO_ENABLED=0 GOOS=linux go build -trimpath -o build/ ./cmd/...
sha256sum build/{market-data,arbitrage-engine,api,notifier} > "$report/binaries.sha256"

(
    cd frontend
    node --version
    npm --version
    test "$(node -p 'process.versions.node')" = "$(node -p 'require("./package.json").engines.node')"
    test "$(npm --version)" = "$(node -p 'require("./package.json").engines.npm')"
    npm ci --no-audit --no-fund
    npm run build
    npm ls --all --json > "$report/npm-tree.json"
) 2>&1 | tee "$report/frontend-build.log"

deploy/compose/check-migrations.sh 2>&1 | tee "$report/migrations.log"
bash qa/smoke/stack.sh "$report" 2>&1 | tee "$report/stack.log"
