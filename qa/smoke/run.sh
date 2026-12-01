#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."

root=${SMOKE_EVIDENCE:-.omo/evidence/qa-smoke}
mkdir -p "$root"
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
echo "Smoke evidence: $report"
git rev-parse HEAD > "$report/revision.txt"
trap 'printf "%s\n" "$?" > "$report/exit-code.txt"' EXIT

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
