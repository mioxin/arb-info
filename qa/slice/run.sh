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
}
trap cleanup EXIT

echo "== frontend build =="
(cd frontend && npm ci --ignore-scripts && npm run build) > "$out/frontend.log" 2>&1
echo "PASS frontend build"

echo "== start synthetic stand =="
go run ./cmd/slice-stand \
  --case testdata/slice/golden-slice \
  --static frontend/dist \
  --addr "127.0.0.1:$port" \
  --delay-start 3s \
  --pace 1 \
  > "$stand_log" 2>&1 &
stand_pid=$!
until curl -fsS "$base/v1/state" > "$out/state-ready.json"; do
  kill -0 "$stand_pid" 2>/dev/null || { cat "$stand_log"; exit 1; }
  sleep 0.1
done
echo "PASS stand ready"

echo "== HTTP/WS/browser-surface verifier =="
go run ./cmd/slice-verify "$base" > "$verify_log" 2>&1
cat "$verify_log"
echo "PASS HTTP/WS lifecycle"

cat > "$out/report.json" <<EOF
{"revision":"$revision","run_at":"$run_at","frontend":true,"stand":true,"http_ws":true,"browser_surface":true}
EOF
