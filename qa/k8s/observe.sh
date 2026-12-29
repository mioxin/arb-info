# shellcheck shell=bash
# What the scenarios of lifecycle.sh observe: how users see a change of the
# installation, and whether the stored data is still there. Sourced after
# cluster.sh; uses the variables and functions of run.sh.

# --- What users see ---

# ask PATH prints the status of one request from this machine through the
# ingress, over a connection of its own. 000 means no answer.
ask() {
    curl -s --max-time 5 -o /dev/null -w '%{http_code}\n' --noproxy '*' --cacert "$runtime/tls.crt" \
        --resolve "arb.localhost:$https_port:127.0.0.1" \
        --header @<(sed -n 's/^api-key /Authorization: Bearer /p' "$secrets") \
        "https://arb.localhost:$https_port$1" || true
}

# wait_for_answer PATH STATUS SECONDS asks until the status matches the regular
# expression, for at most so long.
wait_for_answer() {
    local deadline=$((SECONDS + $3))
    until [[ $(ask "$1") =~ ^($2)$ ]]; do
        ((SECONDS < deadline)) || return 1
        sleep 0.5
    done
}

# requests PATH asks about three times a second, until it is stopped, and
# prints for each request: time, status, status of the retry or "-".
requests() {
    local first second
    while :; do
        first=$(ask "$1")
        second=-
        [[ $first == 200 ]] || second=$(sleep 0.2 && ask "$1")
        echo "$EPOCHREALTIME $first $second"
        sleep 0.25
    done
}

# queries asks PostgreSQL inside its pod in the same way, without a retry.
queries() {
    local answer
    while :; do
        answer=$(sql 'SELECT 200' 2> /dev/null) || answer=000
        echo "$EPOCHREALTIME $answer -"
        sleep 0.25
    done
}

# traffic_start NAME starts requests to the API and to the page, queries, and
# one subscriber of the stream: the example client of docs/api, which runs next
# to the node as another machine would.
traffic_start() {
    traffic=$report/$1
    requests "/v1/history?limit=1" > "$traffic-api.txt" &
    pids+=("$!")
    requests / > "$traffic-page.txt" &
    pids+=("$!")
    queries > "$traffic-postgres.txt" &
    pids+=("$!")
    clients+=("$cluster_name-client-stream")
    ARB_API_KEY=$(sed -n 's/^api-key //p' "$secrets") docker run -d --name "$cluster_name-client-stream" \
        --network "k3d-$cluster_name" --add-host "arb.localhost:$address" \
        --volume "$PWD/build/wsclient:/wsclient:ro" --volume "$runtime/tls.crt:/tls.crt:ro" \
        --env SSL_CERT_FILE=/tls.crt --env ARB_API_KEY "$PROBE_IMAGE" \
        /wsclient -url https://arb.localhost -preset fee-low -size 100 > /dev/null
    for _ in {1..60}; do
        ! docker logs "$cluster_name-client-stream" 2>&1 | grep '^change ' > /dev/null || return 0
        sleep 0.5
    done
    docker logs "$cluster_name-client-stream"
    fail "$1: the stream shows no change before the scenario"
}

# traffic_stop first waits for the end of the replaced pods: Helm does not, and
# they still hold streams. Then it goes on until the stream has lasted for 7 s,
# so that the state afterwards counts. After an outage of PostgreSQL this takes
# longer: the client waits up to 30 s before it tries again, and the API closes
# a stream after 5 s when it cannot check the access.
traffic_stop() {
    local ending lasting=0
    for _ in {1..150}; do
        ending=$(kubectl -n arb get pods -o json | jq '[.items[] | select(.metadata.deletionTimestamp)] | length') || return
        ((ending > 0)) || break
        sleep 1
    done
    ((ending == 0)) || fail "$ending pods do not end"
    for _ in {1..90}; do
        lasting=$((lasting + 1))
        [[ $(docker logs "$cluster_name-client-stream" 2>&1 | grep -v '^change ' | tail -n 1) == snapshot* ]] || lasting=0
        ((lasting < 7)) || break
        sleep 1
    done
    kill "${pids[@]}"
    wait "${pids[@]}" 2> /dev/null || true
    pids=()
    docker logs --timestamps "$cluster_name-client-stream" > "$traffic-stream.txt" 2>&1
    docker rm -f "${clients[@]}" > /dev/null
    clients=()
}

# away FILE prints the length of the longest failure: seconds between the last
# good answer before it and the first one after it. Too few answers, or a
# failure at the end, are an error.
away() {
    awk '
        {status = $3 == "-" ? $2 : $3}
        status == 200 {if (failing && $1 - last > longest) longest = $1 - last; failing = 0; last = $1; good++}
        status != 200 {failing = 1}
        END {
            if (good < 10 || failing) {print "FAIL no lasting answer, " good + 0 " good ones: " FILENAME > "/dev/stderr"; exit 1}
            printf "%.1f\n", longest
        }' "$1"
}

# stream_away FILE prints the same for the stream, from the loss of the
# connection to the next snapshot. Changes must follow the last snapshot.
stream_away() {
    awk '
        function seconds(stamp,  part) {split(stamp, part, /[T:Z]/); return part[2] * 3600 + part[3] * 60 + part[4]}
        {now = seconds($1); if (now < before) now += 86400; before = now}
        $2 == "reconnect" && !lost {lost = now}
        $2 == "snapshot" {if (lost && now - lost > longest) longest = now - lost; lost = 0; changes = 0; seen = 1}
        $2 == "change" {changes++}
        $2 == "stopped:" {seen = 0}
        END {
            if (!seen || lost || !changes) {print "FAIL the stream did not go on: " FILENAME > "/dev/stderr"; exit 1}
            printf "%.1f\n", longest
        }' "$1"
}

# collectors_away TIME prints for how many seconds since TIME the longest gap
# in the series of a market lasted: market-data writes a sample every second.
# A series that has ended is an error.
collectors_away() {
    kubectl -n arb exec victoriametrics-0 -- wget -q -O - \
        "http://127.0.0.1:8428/api/v1/export?match[]=arb_l2_ready&start=$1" |
        jq -s -e 'if length != 5 or any(.[]; now - (.timestamps | max) / 1000 > 15)
            then error("a market has no new samples") else . end | [.[].timestamps | select(length > 1) | [.[1:], .[:-1]] | transpose[] | .[0] - .[1]] | max / 1000'
}

# --- What the monitoring sees ---

# collected QUERY prints the answer of VictoriaMetrics as JSON.
collected() {
    kubectl -n arb exec victoriametrics-0 -- wget -q -O - \
        "http://127.0.0.1:8428/api/v1/query?query=$(jq -rn --arg query "$1" '$query | @uri')" | jq -c .data.result
}
# probe_is VALUE: the probe of the API succeeds (1) or fails (0).
probe_is() { [[ $(collected probe_success | jq -r '.[].value[1]') == "$1" ]]; }

# add_the_probe_key does what an operator does after the first login. Until
# then the probe runs, but the API refuses it.
add_the_probe_key() {
    probe_is 0 || fail "the probe does not fail without a key"
    sed -n 's/^api-key //p' "$secrets" > "$runtime/credentials/probe/api-key"
    deploy/helm/create-secrets.sh "$runtime/credentials" | kubectl -n arb apply --server-side -f - >> "$report/secrets.log"
}

# grafana PATH asks as the admin, over the port that monitoring_works forwards;
# the password is no process argument.
grafana() {
    curl -fsS --noproxy '*' --max-time 10 "http://127.0.0.1:$grafana_port$1" \
        -K <(sed -n 's/^GF_SECURITY_ADMIN_PASSWORD=\(.*\)/user = "admin:\1"/p' "$runtime/credentials/grafana.env")
}

# processes_seen: the query of the rule "Service down" finds as many processes
# as each service should have.
processes_seen() {
    collected "$("$tools/yq" '.groups[].rules[] | select(.uid == "service-down").data[0].model.expr' \
        deploy/monitoring/grafana/rules.yaml)" > "$report/processes.json"
    jq -e 'length == 5 and all(.value[1] == "0")' "$report/processes.json" > /dev/null
}

# rules_work: Grafana has every rule of the file, and each was evaluated on
# data.
rules_work() {
    grafana /api/prometheus/grafana/api/v1/rules > "$report/rules.json" 2> /dev/null &&
        jq -e --argjson expected "$("$tools/yq" -o json -I 0 '[.groups[].rules[].title] | sort' deploy/monitoring/grafana/rules.yaml)" '
            [.data.groups[].rules[]] | (map(.name) | sort) == $expected and all(.health == "ok")' "$report/rules.json" > /dev/null
}

# dashboards_loaded: Grafana has every dashboard of the directory.
dashboards_loaded() {
    grafana '/api/search?type=dash-db' > "$report/dashboards.json" 2> /dev/null &&
        jq -e --argjson expected "$(jq -s 'map(.uid) | sort' deploy/monitoring/dashboards/*.json)" \
            '(map(.uid) | sort) == $expected' "$report/dashboards.json" > /dev/null
}

# provisioning_errors FILE prints what Grafana could not load. The chart has no
# directory for plugins, which Grafana reports as an error too.
provisioning_errors() { grep -E 'logger=provisioning.* level=error' "$1" | grep -v '^logger=provisioning.plugins .*/plugins: no such file or directory'; }

# monitoring_works waits until VictoriaMetrics sees all processes, the probe
# succeeds, and Grafana has all its rules and dashboards.
monitoring_works() {
    local missing name
    ( exec_kubectl -n arb port-forward --address 127.0.0.1 deployment/grafana "$grafana_port:3000" ) > "$report/port-forward-grafana.log" 2>&1 &
    pids+=("$!")
    for _ in {1..90}; do
        missing=''
        processes_seen || missing+=" processes"
        probe_is 1 || missing+=" probe"
        rules_work || missing+=" rules"
        dashboards_loaded || missing+=" dashboards"
        [[ -n $missing ]] || break
        sleep 1
    done
    # It may have ended already; the reason is printed below.
    kill "${pids[@]}" 2> /dev/null || true
    pids=()
    for name in grafana blackbox; do kubectl -n arb logs "deployment/$name" > "$report/$name.log"; done
    if [[ -n $missing ]]; then
        cat "$report/processes.json"
        collected '{__name__=~"up|probe_success"}' | jq -c '.[]'
        jq -c '.data.groups[].rules[] | [.name, .health, .lastError]' "$report/rules.json" || true
        fail "the monitoring does not work:$missing"
    fi
    ! provisioning_errors "$report/grafana.log" || fail "Grafana did not load all its files"
}

# --- What is stored ---

# stored TIME prints a line for everything that was stored before TIME (Unix
# seconds) and never changes afterwards: rows, archive objects, series.
stored() {
    local until="to_timestamp($1)" archive samples
    sql "
        SELECT 'user', user_id, md5(u::text) FROM arb.users u WHERE created_at < $until
        UNION ALL SELECT 'grant', user_id, md5(g::text) FROM arb.grants g WHERE granted_at < $until
        UNION ALL SELECT 'key', key_id, md5((to_jsonb(k) - 'last_used_at')::text) FROM arb.api_keys k WHERE created_at < $until
        UNION ALL SELECT 'view', user_id, md5(s::text) FROM arb.user_settings s WHERE updated_at < $until" || return
    sql "
        SELECT 'event', epoch, partition, count(*), md5(string_agg(e::text, '' ORDER BY episode_id, revision))
        FROM arb.signal_events e WHERE recorded_at < $until GROUP BY epoch, partition" || return
    # shellcheck disable=SC2016 # expanded in the pod
    archive='
        s3() { curl -fsS --aws-sigv4 aws:amz:us-east-1:s3 --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" "http://127.0.0.1:8333/arb-archive$1"; }
        list=$(s3 "?list-type=2&prefix=l2/") || exit 1
        case $list in *"<IsTruncated>true"*) echo "more than one page of objects" >&2; exit 1 ;; esac
        for key in $(echo "$list" | sed "s/<Key>/\n/g" | sed -n "s/^\(l2[^<]*\)<.*/\1/p"); do
            s3 "/$key" > /tmp/object || exit 1
            echo "object|$key|$(sha256sum < /tmp/object)"
        done'
    kubectl -n arb exec s3-0 -- sh -c "$archive" || return
    samples=$(kubectl -n arb exec victoriametrics-0 -- wget -q -O - \
        "http://127.0.0.1:8428/api/v1/export?match[]={__name__=~\"arb_l2_.*\"}&start=$(($1 - 7200))&end=$1" |
        jq -c '.metric as $metric | [.timestamps, .values] | transpose[] | [$metric, .]' | sort) || return
    [[ -z $samples ]] || echo "series|$(wc -l <<< "$samples") samples|$(md5sum <<< "$samples")"
}

# data_save notes what was stored 10 s ago, so that nothing of it is still being
# written; data_check NAME fails if any of it is missing or different.
data_save() {
    local kind missing
    for _ in {1..15}; do
        data_until=$(($(date +%s) - 10)) missing=''
        stored "$data_until" > "$report/data.txt" || fail "the stored data cannot be read"
        for kind in user grant key view event object series; do
            grep -q "^$kind|" "$report/data.txt" || missing+=" $kind"
        done
        [[ -n $missing ]] || return 0
        sleep 1
    done
    fail "not stored, so nothing would be compared:$missing"
}
data_check() {
    local now=$report/data-after-$1.txt lost
    stored "$data_until" > "$now" || fail "$1: the stored data cannot be read"
    lost=$(grep -vxFf "$now" "$report/data.txt" || true)
    [[ -z $lost ]] || { echo "$lost"; fail "$1: stored data is lost or different"; }
}
