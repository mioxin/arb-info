#!/usr/bin/env bash
set -euo pipefail
report=$1
shift
compose=("$@")
declared=$("${compose[@]}" config --services)
planned=$(jq -er 'keys[]' "$report/compose-graph.json" | LC_ALL=C sort)
if [[ -z "$declared" || -z "$planned" || $(LC_ALL=C sort <<< "$declared") != "$planned" ]]; then
    echo 'Compose service inventory is empty or differs from the dependency graph' >&2
    exit 1
fi
while read -r svc; do
    container=$("${compose[@]}" ps --all --quiet "$svc")
    if [[ -z "$container" ]]; then
        echo "No container for $svc" >&2
        exit 1
    fi
    docker inspect --format "$svc {{.Config.Image}} {{.Image}}" "$container"
done <<< "$declared" > "$report/images.txt"
captured=$(awk 'NF != 3 || $3 !~ /^sha256:[[:xdigit:]]+$/ || length($3) != 71 {exit 1} {print $1}' \
    "$report/images.txt" | LC_ALL=C sort)
if [[ -z "$captured" || "$captured" != "$planned" ]]; then
    echo 'Image inventory is incomplete' >&2
    exit 1
fi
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
