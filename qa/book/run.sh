#!/usr/bin/env bash
# qa-book: replay every synthetic depth-stream case and gate on the results.
# Exits nonzero if any case fails; remaining cases still run so the report
# stays complete. The combined report is retained under build/qa-book/ with
# the revision and a timestamp.
set -euo pipefail
cd "$(dirname "$0")/../.."

out=build/qa-book
mkdir -p "$out"
revision=$(git rev-parse HEAD)
run_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
report="$out/report.json"
: > "$report"
printf '{"revision":"%s","run_at":"%s","cases":[' "$revision" "$run_at" >> "$report"

status=0
first=1
run_case() {
  local venue=$1 case=$2 name=$3 passed=true
  if ! go run ./cmd/book-verify -venue "$venue" -case "$case" > "$out/$name.json" 2> "$out/$name.err"; then
    status=1
    passed=false
    echo "FAIL $name"
    cat "$out/$name.err"
  else
    echo "PASS $name"
  fi
  if [ $first -eq 1 ]; then first=0; else printf ',' >> "$report"; fi
  printf '{"name":"%s","venue":"%s","passed":%s}' "$name" "$venue" "$passed" >> "$report"
}

# Binance cases sit directly under the root; native venue cases under
# testdata/book-replay/<venue>/<case>/.
for case in testdata/book-replay/*/case.json; do
  run_case binance "$case" "$(basename "$(dirname "$case")")"
done
for venue in bybit okx bitget; do
  for case in testdata/book-replay/"$venue"/*/case.json; do
    run_case "$venue" "$case" "$venue-$(basename "$(dirname "$case")")"
  done
done
printf ']}\n' >> "$report"

exit $status
