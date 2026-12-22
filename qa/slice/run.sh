#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."

out=build/qa-slice
mkdir -p "$out"
revision=$(git rev-parse HEAD)
run_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
port=$((18000 + $$ % 1000))
base="http://127.0.0.1:$port"
stand_log="$out/stand.log"
verify_log="$out/verify.log"

cleanup() {
  if [[ -n "${stand_pid:-}" ]]; then
    kill "$stand_pid" 2>/dev/null || true
    wait "$stand_pid" 2>/dev/null || true
  fi
  if [[ -n "${browser_pid:-}" ]]; then
    kill "$browser_pid" 2>/dev/null || true
    wait "$browser_pid" 2>/dev/null || true
  fi
  if [[ -n "${verify_pid:-}" ]]; then
    kill "$verify_pid" 2>/dev/null || true
    wait "$verify_pid" 2>/dev/null || true
  fi
}
trap cleanup EXIT

echo "== frontend build =="
(cd frontend && npm ci --ignore-scripts && npm test && npm run build) > "$out/frontend.log" 2>&1
echo "PASS frontend build"

echo "== browser dependencies =="
(cd qa/slice/browser && npm ci --ignore-scripts)
if ! command -v google-chrome >/dev/null 2>&1 && ! command -v chromium >/dev/null 2>&1; then
  (cd qa/slice/browser && npx playwright install chromium) > "$out/browser-install.log" 2>&1
fi
echo "PASS browser dependencies"

echo "== start synthetic stand =="
go build -o "$out/slice-stand" ./cmd/slice-stand
"$out/slice-stand" \
  --case testdata/slice/golden-slice \
  --static frontend/dist \
  --addr "127.0.0.1:$port" \
  --delay-start 1s \
  --horizon-ms 100 \
  --pace 60 \
  --wait-start \
  > "$stand_log" 2>&1 &
stand_pid=$!
until curl -fsS "$base/v1/state" > "$out/state-ready.json" 2>/dev/null; do
  kill -0 "$stand_pid" 2>/dev/null || { cat "$stand_log"; exit 1; }
  sleep 0.1
done
echo "PASS stand ready"

echo "== HTTP/WS lifecycle verifier =="
set +e
go run ./cmd/slice-verify "$base" > "$verify_log" 2>&1 &
verify_pid=$!

echo "== Playwright browser lifecycle =="
browser_path=""
if command -v google-chrome >/dev/null 2>&1; then
  browser_path=$(command -v google-chrome)
elif command -v chromium >/dev/null 2>&1; then
  browser_path=$(command -v chromium)
fi
SLICE_BASE_URL="$base" SLICE_CHROMIUM_PATH="$browser_path" \
  bash -c 'cd qa/slice/browser && npm test' > "$out/browser.log" 2>&1 &
browser_pid=$!

wait "$browser_pid"
browser_status=$?
wait "$verify_pid"
verify_status=$?
set -e
cat "$verify_log"
cat "$out/browser.log"
if [[ "$verify_status" -ne 0 ]]; then
  echo "FAIL HTTP/WS lifecycle"
  exit "$verify_status"
fi
echo "PASS HTTP/WS lifecycle"
if [[ "$browser_status" -ne 0 ]]; then
  echo "FAIL Playwright browser lifecycle"
  exit "$browser_status"
fi
echo "PASS Playwright browser lifecycle"

cat > "$out/report.json" <<EOF
{"revision":"$revision","run_at":"$run_at","frontend":true,"stand":true,"http_ws":true,"playwright":true}
EOF
