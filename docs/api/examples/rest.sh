#!/usr/bin/env bash
# REST walkthrough with a platform key: presets, the current snapshot,
# history paging with filters, and the saved view.
#
#   ARB_API_KEY=arbk_... [ARB_BASE_URL=http://127.0.0.1:8080] docs/api/examples/rest.sh
#
# Optional: ARB_SETTINGS_PRESET and ARB_SETTINGS_SIZE save a new view
# (the key needs the settings scope). Needs curl and jq.
set -euo pipefail

base=${ARB_BASE_URL:-http://127.0.0.1:8080}
: "${ARB_API_KEY:?set ARB_API_KEY to a platform key (arbk_...)}"

# The key travels in a header read from a file descriptor, so it never
# appears in the process list; never put it in the URL.
get() {
    curl --fail-with-body --silent --show-error \
        --header @<(printf 'Authorization: Bearer %s\n' "$ARB_API_KEY") \
        "$base$1"
}

echo "== presets"
presets=$(get /v1/presets)
jq -r '.[] | "\(.preset_version) sizes=\(.quote_budgets | join(",")) quote=\(.quote_asset_id) fees=\(.fee_source) reviewed=\(.reviewed_on)"' <<<"$presets"
preset=$(jq -r '.[0].preset_version' <<<"$presets")
size=$(jq -r '.[0].quote_budgets[0]' <<<"$presets")

echo "== snapshot $preset/$size"
# The view is passed explicitly here; without view parameters the key
# owner's saved view applies.
get "/v1/signals?preset_version=$preset&requested_quote=$size" |
    jq -r '"epoch=\(.epoch) cursor=\(.cursor) signals=\(.signals | length)",
           (.signals[] | "  \(.episode_id) rev=\(.revision) net=\(.net_profit_quote) expires_at_ms=\(.expires_at_ms)")'

echo "== history of $preset/$size, newest first, 3 pages of 2"
query="preset_version=$preset&requested_quote=$size&limit=2"
after=""
for page in 1 2 3; do
    body=$(get "/v1/history?$query${after:+&after=$after}")
    jq -r --arg page "$page" '"page \($page): \(.changes | length) changes",
        (.changes[] | "  \(.type) \(.signal.episode_id // .episode_id) rev=\(.signal.revision // .revision)")' <<<"$body"
    after=$(jq -r '.next // empty' <<<"$body")
    # The token is opaque base64url: pass it back unchanged.
    [[ -n $after ]] || { echo "last page"; break; }
done

echo "== history of the last hour"
now=$(get /v1/clock | jq -r .now_ms)
get "/v1/history?from_ms=$((now - 3600000))&to_ms=$now&limit=5" | jq -r '"\(.changes | length) changes, more=\(.next != null)"'

echo "== settings"
get /v1/settings | jq -r '"saved view: \(.preset_version)/\(.requested_quote)"'
if [[ -n ${ARB_SETTINGS_PRESET:-} && -n ${ARB_SETTINGS_SIZE:-} ]]; then
    jq -n --arg p "$ARB_SETTINGS_PRESET" --arg s "$ARB_SETTINGS_SIZE" '{preset_version: $p, requested_quote: $s}' |
        curl --fail-with-body --silent --show-error --request PUT \
            --header @<(printf 'Authorization: Bearer %s\n' "$ARB_API_KEY") \
            --header 'Content-Type: application/json' --data-binary @- "$base/v1/settings" |
        jq -r '"saved view now: \(.preset_version)/\(.requested_quote)"'
fi
