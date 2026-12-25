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
    image_report="$report/image-$svc.json"
    trivy image --image-src docker --scanners vuln --timeout 5m --format json \
        --exit-code 0 --list-all-pkgs --output "$image_report" "$id"
    if ! jq -se --arg service "$svc" '
        def nonempty_string: type == "string" and length > 0;
        def versioned_package: (.Name | nonempty_string) and (.Version | nonempty_string);
        length == 1 and (.[0] |
            if $service == "frontend" then
                .Metadata.OS.Family == "alpine" and
                any(.Results[]?;
                    .Class == "os-pkgs" and .Type == "alpine" and
                    any(.Packages[]?; .Name == "busybox-extras" and versioned_package))
            else
                any(.Results[]?;
                    (.Class == "os-pkgs" or .Class == "lang-pkgs") and
                    any(.Packages[]?; versioned_package))
            end)
    ' "$image_report" >/dev/null; then
        echo "Trivy package analysis missing for $svc ($image_report)" >&2
        exit 1
    fi
done < "$report/images.txt"
trivy --version > "$report/trivy-version.txt"

# Collection and package coverage do not decide the vulnerability verdict.
# Every entry in vulnerability-exceptions.json must carry an exact reviewed
# applicability rationale and a recheck date, as described in docs/smoke.md.
jq -n --arg today "$(date -u +%F)" \
    --argjson exceptions "$(cat "$(dirname "$0")/vulnerability-exceptions.json")" \
    --rawfile inventory "$report/images.txt" \
    --slurpfile go "$report/go-vulnerabilities.jsonl" \
    --slurpfile npm "$report/npm-audit.json" \
    -f "$(dirname "$0")/vulnerability-policy.jq" "$report"/image-*.json

# Exceptions about to end do not fail the run; GitHub shows this line on the
# pull request.
jq -r --arg soon "$(date -u -d '+7 days' +%F)" '
    map(select(.recheck_on <= $soon)) | group_by(.recheck_on)[]
    | "::warning file=qa/smoke/vulnerability-exceptions.json::\(length) vulnerability exceptions stop applying on \(.[0].recheck_on)"
' "$(dirname "$0")/vulnerability-exceptions.json"
