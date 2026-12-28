# shellcheck shell=bash
# Proof that /metrics of the services cannot be read through a public
# address, for the stands that have one (qa/channels, qa/k8s).

# is_metrics FILE: the file holds the metrics of a service.
is_metrics() { grep -q '^go_goroutines ' "$1"; }

# metrics_are_closed REPORT DIRECT ORIGIN CURL... asks the public ORIGIN for
# every path that could lead to the metrics. The web page may answer any of
# them, so the body counts and not the status. DIRECT is what a service showed
# on its own port: without metrics there, a refusal would prove nothing.
metrics_are_closed() {
    local report=$1 direct=$2 origin=$3 path status body
    shift 3
    is_metrics "$direct" || { echo "FAIL the service shows no metrics on its own port"; return 1; }
    body=$(mktemp)
    for path in /metrics /metrics/ //metrics /v1/metrics /v1/../metrics /v1/%2e%2e/metrics /v1/..%2fmetrics; do
        status=$("$@" --path-as-is -w '\n%{http_code}' "$origin$path" > "$body" && tail -n 1 "$body") ||
            { echo "FAIL no answer to $path"; rm -f "$body"; return 1; }
        echo "$path $status" >> "$report/metrics-public.txt"
        ! is_metrics "$body" || { echo "FAIL $origin$path shows the metrics"; rm -f "$body"; return 1; }
    done
    rm -f "$body"
}
