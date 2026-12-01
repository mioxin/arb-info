#!/usr/bin/env bash
set -euo pipefail
report=$1
govulncheck -version > "$report/govulncheck-version.txt"
govulncheck -json ./... > "$report/go-vulnerabilities.jsonl"
(
    cd frontend
    rc=0
    npm audit --json > "$report/npm-audit.json" || rc=$?
    jq -e '.metadata.vulnerabilities | type == "object"' "$report/npm-audit.json" >/dev/null
    if (( rc != 0 )); then
        # npm also exits nonzero for a completed audit with advisories.
        jq -e '.metadata.vulnerabilities.total > 0 and (.error == null)' "$report/npm-audit.json" >/dev/null
    fi
)
while read -r svc ref id; do
    echo "Scanning $svc ($ref, $id)"
    trivy image --image-src docker --scanners vuln --timeout 5m --format json \
        --output "$report/image-$svc.json" "$id"
done < "$report/images.txt"
trivy --version > "$report/trivy-version.txt"
