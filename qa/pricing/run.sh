#!/usr/bin/env bash
# qa-pricing: run the pricing acceptance suite. Two layers:
#   1. the package tests, which include the randomized rational
#      cross-checks, fee monotonicity and the recorded-fixture verification;
#   2. the CLI replay of every recorded case through pricing-verify.
# A mutation probe proves the gate bites: a flipped expectation must fail.
# Exits nonzero on any failure; the report is retained under build/qa-pricing.
set -euo pipefail
cd "$(dirname "$0")/../.."

out=build/qa-pricing
mkdir -p "$out"
revision=$(git rev-parse HEAD)
run_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
report="$out/report.json"
: > "$report"
printf '{"revision":"%s","run_at":"%s","cases":[' "$revision" "$run_at" >> "$report"

status=0
first=1

run_case() {
  local name=$1 passed=true
  if ! go run ./cmd/pricing-verify -case "$2" > "$out/$name.json" 2> "$out/$name.err"; then
    status=1
    passed=false
    echo "FAIL $name"
    cat "$out/$name.err"
  else
    echo "PASS $name"
  fi
  if [ $first -eq 1 ]; then first=0; else printf ',' >> "$report"; fi
  printf '{"name":"%s","passed":%s}' "$name" "$passed" >> "$report"
}

echo "== package tests =="
if ! go test -count=1 -race -shuffle=on ./internal/pricing/ > "$out/tests.log" 2>&1; then
  status=1
  echo "FAIL package tests"
  cat "$out/tests.log"
else
  echo "PASS package tests"
fi
if [ $first -eq 1 ]; then first=0; else printf ',' >> "$report"; fi
printf '{"name":"package-tests","passed":%s}' "$([ $status -eq 0 ] && echo true || echo false)" >> "$report"

echo "== recorded cases =="
for case in testdata/pricing/*/case.json; do
  name=$(basename "$(dirname "$case")")
  run_case "$name" "$case"
done

echo "== mutation probe =="
probe_dir=$(mktemp -d)
trap 'rm -rf "$probe_dir"' EXIT
sed 's/"net_profit_quote": "1.798"/"net_profit_quote": "1.797"/'   testdata/pricing/golden/case.json > "$probe_dir/case.json"
probe_status=0
go run ./cmd/pricing-verify -case "$probe_dir/case.json" > "$out/mutation-probe.json" 2> "$out/mutation-probe.err" || probe_status=$?
if [ "$probe_status" -eq 0 ]; then
  status=1
  echo "FAIL mutation probe: the gate accepted a corrupted expectation"
else
  echo "PASS mutation probe"
fi
printf ',' >> "$report"
printf '{"name":"mutation-probe","passed":%s}' "$([ $probe_status -ne 0 ] && echo true || echo false)" >> "$report"

printf ']}
' >> "$report"
exit $status
