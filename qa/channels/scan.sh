#!/usr/bin/env bash
# Leak scan: scan.sh SECRETS DIR. SECRETS holds "label value" lines. When a
# file under DIR contains one of the values, as text, in hex (as PostgreSQL
# logs a bytea) or in base64 (as Kubernetes shows a Secret), or any platform
# token, it names the label and the file and deletes the file, so that it is
# not retained as evidence.
# Exit status: 0 nothing found, 3 found and deleted. Any other status, also an
# unexpected abort, means that the scan is incomplete.
set -euo pipefail
secrets=$1 dir=$2
found=0
incomplete=0
matches=$(mktemp)
trap 'rm -f -- "$matches"' EXIT

# search LABEL GREP_OPTION... deletes and reports the matching files.
search() {
    local label=$1 file rc=0
    shift
    grep -rlZa "$@" -- "$dir" > "$matches" || rc=$?
    ((rc <= 1)) || incomplete=1
    while IFS= read -r -d '' file; do
        echo "LEAK: $label in ${file#"$dir"/}; the file was deleted"
        rm -f -- "$file"
        found=1
    done < "$matches"
}

# base64_forms VALUE prints how VALUE looks inside a longer text in base64: one
# form for each position in a group of three bytes, without the characters at
# the ends that depend on its neighbours.
base64_forms() {
    local pad text
    for pad in "" x xx; do
        text=$(printf '%s%s' "$pad" "$1" | base64 -w 0)
        case $text in
        *==) text=${text%???} ;;
        *=) text=${text%??} ;;
        esac
        case $pad in
        x) text=${text:2} ;;
        xx) text=${text:3} ;;
        esac
        printf '%s\n' "$text"
    done
}

count=0
while read -r label value; do
    if [[ ${#value} -lt 8 ]]; then
        echo "leak scan: $label has no usable value"
        incomplete=1
        continue
    fi
    search "$label" -F -f <(printf '%s\n' "$value"; printf '%s' "$value" | od -An -v -tx1 | tr -d ' \n'; echo; base64_forms "$value")
    count=$((count + 1))
done < "$secrets"
search "platform token" -E -e 'arb[iskt]_[A-Za-z0-9_-]{43}'
((incomplete == 0)) || exit 2
((found == 0)) || exit 3
echo "$count secrets searched in $(find "$dir" -type f | wc -l) files; none found"
