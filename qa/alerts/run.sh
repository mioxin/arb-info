#!/usr/bin/env bash
# Acceptance of the monitoring: the real stack with the shipped scraping,
# probe, dashboards and alert rules. Every rule must be silent while the stack
# is healthy, fire on its real fault, reach a webhook and resolve. A rule that
# no fault covers fails the run.
#
# Two Grafanas run side by side. One has the shipped files. The other has the
# same rules with shorter times, which `faster` lists; the faults use it. The
# collection is faster too.
set -euo pipefail
# Numbers with a point, whatever the language of the machine.
export LC_ALL=C
cd "$(dirname "$0")/../.."

root=${ALERTS_EVIDENCE:-.omo/evidence/qa-alerts}
mkdir -p "$root"
report=$(mktemp -d "$(realpath "$root")/run.XXXXXXXX")
runtime=$(mktemp -d)
git rev-parse --verify HEAD > "$report/revision.txt"
git status --porcelain > "$report/worktree-status.txt"
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR QA_RUNTIME=$runtime QA_REPORT_DIR=$report
QA_USER=$(id -u):$(id -g)
export QA_USER
project="arb-qa-alerts-$$"
dc() {
    docker compose -p "$project" -f compose.yaml -f deploy/compose/apps.yaml \
        -f deploy/compose/monitoring.yaml -f qa/alerts/compose.yaml "$@"
}

source qa/nats.sh
cp deploy/nats/nats.conf "$runtime/nats.conf"

# SeaweedFS writes the ID of its access key, which is no secret, to its log.
secrets=$runtime/secrets
sed -nE 's/^((POSTGRES_[A-Z_]*PASSWORD|AWS_SECRET_ACCESS_KEY|GF_SECURITY_ADMIN_PASSWORD))=/\1 /p' \
    "$ARB_LOCAL_ENV_DIR"/{postgres,s3,grafana}.env > "$secrets"
nats_seeds "$ARB_LOCAL_ENV_DIR" >> "$secrets"
# The container user must read it; mktemp made the directory private.
chmod 0711 "$runtime"
printf '7000000001:%s' "$(openssl rand -hex 16)" > "$runtime/bot-token"
printf 'bot-token %s\n' "$(cat "$runtime/bot-token")" >> "$secrets"

cleanup() {
    local rc=$? scanned=0
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    dc logs --no-color > "$report/stack.log" 2>&1
    dc ps -a > "$report/containers.txt" 2>&1
    if dc --profile empty down --volumes --rmi local --remove-orphans > "$report/compose-down.log" 2>&1; then
        rm -- "$ARB_LOCAL_ENV_DIR"/{*.env,nats-operator.seed,nats-users.conf,probe/api-key}
        rmdir -- "$ARB_LOCAL_ENV_DIR/probe" "$ARB_LOCAL_ENV_DIR"
    else
        echo "FAIL the stack $project is still there; its credentials: $ARB_LOCAL_ENV_DIR"
        rc=$((rc == 0 ? 1 : rc))
    fi
    bash qa/channels/scan.sh "$secrets" "$report" > "$runtime/scan.log" 2>&1 || scanned=$?
    if ((scanned != 0)); then
        echo "FAIL leak scan"
        ((scanned == 3)) || find "$report" -type f -delete
        rc=$((rc == 0 ? 1 : rc))
    fi
    cat "$runtime/scan.log"
    cp "$runtime/scan.log" "$report/leak-scan.txt"
    rm -rf -- "$runtime"
    printf '%s\n' "$rc" > "$report/exit-code.txt"
    echo "evidence: $report"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

say() { printf '%4ds %s\n' "$SECONDS" "$*"; }
fail() { say "FAIL $*"; exit 1; }
# within SECONDS TEXT COMMAND... repeats the command until it succeeds.
within() {
    local deadline=$((SECONDS + $1)) text=$2
    shift 2
    until "$@"; do
        ((SECONDS < deadline)) || fail "$text"
        sleep 1
    done
}

# --- the two Grafanas

# faster FILE prints the file with the times of the test. Every shipped text
# must exist, so a changed rule cannot leave the test with an old one.
faster() {
    local text from to
    text=$(< "$1")
    while IFS='|' read -r from to; do
        [[ $text == *"$from"* ]] || { echo "$1 has no \"$from\"" >&2; return 1; }
        text=${text//"$from"/"$to"}
    done
    printf '%s\n' "$text"
}
faster deploy/monitoring/grafana/rules.yaml > "$runtime/rules.yaml" << 'END'
interval: 1m|interval: 10s
for: 10m|for: 10s
for: 5m|for: 10s
for: 3m|for: 10s
for: 2m|for: 10s
for: 1m|for: 10s
[10m]|[1m]
[5m]|[1m]
[1h]|[2m]
params: [60]|params: [30]
params: [300]|params: [60]
params: [2]|params: [0]
END
faster deploy/monitoring/scrape.yaml > "$runtime/scrape.yaml" << 'END'
scrape_interval: 15s|scrape_interval: 5s
scrape_interval: 30s|scrape_interval: 10s
END
faster deploy/monitoring/grafana/notifications.yaml > "$runtime/notifications.yaml" << 'END'
group_wait: 30s|group_wait: 1s
group_interval: 5m|group_interval: 5s
END

# While the store collects its first data, the fast Grafana asks another one,
# which does not run at first and then is empty.
faster deploy/monitoring/grafana/datasource.yaml > "$runtime/datasource.yaml" << 'END'
http://victoriametrics:|http://victoriametrics-empty:
END

# grafana NAME PATH [CURL-OPTION...] asks as the admin; the password is no process argument.
grafana() {
    curl --noproxy '*' -fsS --max-time 10 "http://$(dc port "$1" 3000)$2" \
        -K <(sed -n 's/^GF_SECURITY_ADMIN_PASSWORD=\(.*\)/user = "admin:\1"/p' "$ARB_LOCAL_ENV_DIR/grafana.env") "${@:3}"
}
rules() { grafana "$1" /api/prometheus/grafana/api/v1/rules | jq -c '[.data.groups[].rules[]]'; }
# all_quiet NAME: every rule has been evaluated on data, and none is active.
all_quiet() {
    rules "$1" > "$runtime/state.json" 2> /dev/null &&
        jq -e --argjson n "$rule_count" 'length == $n and all(.health == "ok" and .state == "inactive"
            and (.alerts | length > 0 and all(.state == "Normal")))' "$runtime/state.json" > /dev/null
}

# alert SENDER STATUS RULE [LABELS [VALUE]] looks at the messages about the
# matching alerts. LABELS is a JSON object that the alert contains, VALUE the
# result of the query. "firing": one of them has begun since $since, so an
# older alert does not count, but one that has ended again does. "resolved":
# there are some, and the last message about each says so.
since=
alert() {
    [[ -f $report/webhook-$1.jsonl ]] || return 1
    jq -es --arg status "$2" --arg rule "$3" --argjson labels "${4:-"{}"}" --argjson value "${5:-null}" --arg since "$since" '
        [.[].alerts[] | select(.labels.alertname == $rule and (.labels | contains($labels))
            and ($value == null or .values.A == $value))]
        | if $status == "firing" then any(.status == "firing" and .startsAt >= $since)
          else group_by(.fingerprint) | map(last.status) | length > 0 and all(. == $status) end' \
        "$report/webhook-$1.jsonl" > /dev/null
}
now() { date -u +%FT%TZ; }
declare -A covered=()
# begin RULE LABELS... waits until these alerts are quiet and notes the start
# of the next fault. An earlier fault shows only after about 40 s, so faults
# closer together than that must not raise the same alert.
begin() {
    while (($# > 0)); do
        within 180 "\"$1\" is not quiet before its fault" quiet "$1" "$2"
        shift 2
    done
    since=$(now)
}
quiet() {
    rules grafana-fast | jq -e --arg rule "$1" --argjson labels "$2" 'any(.[]; .name == $rule) and
        all(.[] | select(.name == $rule) | .alerts[] | select(.labels | contains($labels)); .state | startswith("Normal"))' > /dev/null
}
# fires RULE [LABELS [VALUE]] and resolves RULE [LABELS]: what the fault that
# began at $since must cause. The times go to faults.tsv.
fires() {
    local raised
    within 150 "\"$1\" does not fire ${2:-}" alert fast firing "$@"
    covered[$1]=1
    raised=$(jq -rs --arg rule "$1" --argjson labels "${2:-"{}"}" --argjson value "${3:-null}" --arg since "$since" '
        [.[].alerts[] | select(.status == "firing" and .labels.alertname == $rule and (.labels | contains($labels))
            and ($value == null or .values.A == $value) and .startsAt >= $since) | .startsAt] | min' "$report/webhook-fast.jsonl")
    printf '%s\t%s\t%s\t%s\n' "$1" "${*:2}" "$since" "$raised" >> "$report/faults.tsv"
    say "fires: $1 ${*:2}, $(($(date -d "$raised" +%s) - $(date -d "$since" +%s))) s after the fault"
}
resolves() {
    within 180 "\"$1\" does not resolve ${2:-}" alert fast resolved "$@"
    say "resolves: $1 ${2:-}"
}

# --- the stack

CGO_ENABLED=0 go build -trimpath -o build/ ./cmd/market-data ./cmd/arbitrage-engine ./cmd/api ./cmd/notifier \
    ./cmd/accessctl ./cmd/partitionctl ./cmd/telegram-fake
# The page is not needed.
mapfile -t services < <(dc config --services | grep -vx frontend)
dc build "${services[@]}" > "$report/compose-build.log" 2>&1 || fail "the images do not build; see compose-build.log"
dc up -d --wait --wait-timeout 180 "${services[@]}" > "$report/compose-up.log" 2>&1 || fail "the stack does not start; see compose-up.log"
say "the stack runs"

# tool ENV_FILE PROGRAM ARGUMENT... runs one of our tools beside the stack.
image=$(dc config --format json | jq -r .services.receiver.image)
tool() {
    docker run --rm --network "${project}_default" --env-file "$ARB_LOCAL_ENV_DIR/$1" \
        --volume "$PWD/build:/tools:ro" --entrypoint "/tools/$2" "$image" "${@:3}"
}

# The probe's key, made the way the operator guide describes.
api=http://$(dc port api 8080)
post() { curl --noproxy '*' -fsS --max-time 10 -H 'Content-Type: application/json' --data @- "$@"; }
invitation=$(tool api.env accessctl invite -role admin -grants api,bot -ttl 10m | tail -n 1)
password=$(openssl rand -hex 16)
printf 'invitation %s\npassword %s\n' "$invitation" "$password" >> "$secrets"
printf '{"invitation":"%s","username":"probe.owner","password":"%s"}' "$invitation" "$password" |
    post "$api/v1/auth/register" > /dev/null
cookie=$(printf '{"username":"probe.owner","password":"%s"}' "$password" |
    post -D - -o /dev/null "$api/v1/auth/login" | sed -n 's/^[Ss]et-[Cc]ookie: \([^;]*\).*/\1/p')
printf 'session %s\n' "${cookie#*=}" >> "$secrets"
owner() { post -H @<(printf 'Cookie: %s' "$cookie") "$api$1" "${@:2}"; }
key=$(printf '{"name":"probe","scopes":["read"]}' | owner /v1/keys | jq -r .secret)
printf 'api-key %s\n' "$key" >> "$secrets"
probe_key() { printf '%s' "$1" > "$ARB_LOCAL_ENV_DIR/probe/api-key"; }
probe_key "$key"

# probe TARGET prints the result of one probe.
probe() {
    dc exec -T blackbox wget -qO- "http://127.0.0.1:9115/probe?module=signals&target=$1" |
        awk '/^probe_(success|http_status_code) /{printf "%s ", $2}'
}
[[ $(probe http://api:8080/v1/signals) == "200 1 " ]] || fail "the probe refuses a good answer"
[[ $(probe http://api:8080/v1/me) == "200 0 " ]] || fail "the probe accepts a wrong body with status 200"
say "the probe checks the status and the body"

# It would send its key to any address, so only its own network may reach it.
address=$(docker inspect "$(dc ps -q blackbox)" | jq -r '.[0].NetworkSettings.Networks[].IPAddress')
reaches() { dc exec -T "$1" wget -T 3 -qO /dev/null "$2" 2> /dev/null; }
reaches victoriametrics "http://$address:9115/-/healthy" || fail "the store does not reach the probe"
reaches receiver http://victoriametrics:8428/health || fail "the receiver has no network"
for host in blackbox "$address"; do
    ! reaches receiver "http://$host:9115/-/healthy" || fail "a container outside of its network reaches the probe"
done
say "only its own network reaches the probe"

# --- a user of Telegram

telegram() { dc exec -T telegram wget -qO- ${2:+--post-data="$2"} "http://127.0.0.1:18081/control/$1"; }
# link ACCOUNT connects the owner to a Telegram account and waits for the
# answer of the bot, which is a message as well.
link() {
    local token
    token=$(owner /v1/telegram/binding < /dev/null | jq -r '.link | split("start=")[1]')
    printf 'binding-token %s\n' "$token" >> "$secrets"
    telegram update "$(jq -nc --argjson id "$1" --arg text "/start $token" '{update_id: (now * 1000 | floor),
        message: {message_id: 1, date: (now | floor), text: $text, chat: {id: $id, type: "private"},
            from: {id: $id, is_bot: false, first_name: "QA"}}}')"
    within 30 "the bot does not answer to a new user" linked "$1"
}
linked() { telegram calls | jq -e --argjson id "$1" 'any(.[]; .chat_id == $id and (.text // "" | contains("Linked to")))' > /dev/null; }
# refused STATUS TEXT END: Telegram refuses every message with this answer, and
# a message about a new rule must end as END. The poll for updates still works.
refused() {
    telegram fault "$(jq -nc --argjson status "$1" --arg text "$2" '{method: "sendMessage", status: $status, description: $text, times: -1}')"
    printf '%s' '{"preset_version":"fee-low","requested_quote":"100","assets":["synthetic:BTC"],"metric":"net_profit_quote","threshold":"0.01"}' |
        owner /v1/rules > /dev/null
    within 60 "no message ends as $3" ended "$3"
}
# rights_are VALUE: the notifier has noticed that the bot has its rights in the
# channel (1) or not (0).
rights_are() { dc exec -T victoriametrics wget -qO- http://notifier:8080/metrics | grep -qx "arb_notifier_channel_rights_ok $1"; }
ended() { dc exec -T victoriametrics wget -qO- http://notifier:8080/metrics | grep -q "^arb_notifier_deliveries_total{state=\"$1\"} [1-9]"; }

# grafana_runs NAME: it is up, and refuses a visitor and the default password.
grafana_runs() {
    local address login code
    within 60 "$1 does not start" grafana "$1" /api/health > /dev/null 2>&1
    address=http://$(dc port "$1" 3000)
    for login in "" admin:admin; do
        code=$(curl --noproxy '*' -s -o /dev/null -w '%{http_code}' ${login:+-u "$login"} "$address/api/search")
        [[ $code == 401 ]] || fail "$1 answers $code to \"$login\""
    done
    say "$1 refuses a visitor and the default password"
}

# It runs from the start, so a new installation must raise no alert either.
grafana_runs grafana

# --- a rule that cannot see is not healthy

grafana_runs grafana-fast
rule_count=$(grep -c '^ *- uid:' deploy/monitoring/grafana/rules.yaml)
rules grafana-fast > "$runtime/titles.json"
[[ $(jq length "$runtime/titles.json") == "$rule_count" ]] || fail "Grafana does not have all $rule_count rules"
# blind ALERT: each rule reports it, or fires itself because the missing data
# is the fault.
blind() {
    local title
    jq -r '.[].name' "$runtime/titles.json" | while read -r title; do
        alert fast firing "$1" "$(jq -nc --arg r "$title" '{rulename: $r}')" || alert fast firing "$title" || exit 1
    done
}
within 120 "a rule is silent without the store" blind DatasourceError
say "every rule reports that the store does not answer"
dc up -d --no-deps victoriametrics-empty >> "$report/compose-up.log" 2>&1
within 120 "a rule is silent without data" blind DatasourceNoData
say "every rule reports that it has no data"

# --- a healthy stack

# value QUERY prints one number from the store.
value() {
    dc exec -T victoriametrics wget -qO- "http://127.0.0.1:8428/api/v1/query?query=$(jq -rn --arg q "$1" '$q | @uri')" |
        jq -r '.data.result[0].value[1] // empty'
}
collected() { [[ $(value 'min(probe_success) * (sum(rate(arb_engine_book_delay_seconds_count[30s])) > bool 0)') == 1 ]]; }
within 90 "the store does not collect the metrics" collected
# From here on the fast Grafana has the shipped file. The file is mounted, so
# it is written in place.
cat deploy/monitoring/grafana/datasource.yaml > "$runtime/datasource.yaml"
grafana grafana-fast /api/admin/provisioning/datasources/reload -X POST > /dev/null
within 90 "the fast rules are not all quiet" all_quiet grafana-fast
cp "$runtime/state.json" "$report/healthy-fast.json"
# raised prints how many alerts have been raised so far. One of the blind time
# may still end now, which is also a message.
raised() { jq -s '[.[].alerts[] | select(.status == "firing") | [.fingerprint, .startsAt]] | unique | length' "$report/webhook-fast.jsonl"; }
before=$(raised)
# That a user blocks the bot is no fault: all rules must stay silent after it.
link 9900001
refused 403 "Forbidden: bot was blocked by the user" blocked
! ended failed || fail "a blocked bot counts as a failure"
telegram clear " "
say "a user has blocked the bot"
# So far there was no channel, which is no fault either. From here on there is one.
printf '{"channel_chat_id":-1000000000001}' | owner /v1/admin/telegram/channel -X PUT > /dev/null
within 30 "the notifier does not check the rights in a new channel" rights_are 1
# One missed scrape makes a rule wait ("pending"), which is no alert.
none_fires() { rules grafana-fast | jq -e --argjson n "$rule_count" 'length == $n and all(.state != "firing")' > /dev/null; }
for _ in {1..6}; do sleep 10; none_fires || fail "a rule fires while all is healthy"; done
[[ $(raised) == "$before" ]] || fail "an alert came while all is healthy"
within 90 "the shipped rules are not all quiet" all_quiet grafana
cp "$runtime/state.json" "$report/healthy-shipped.json"
[[ ! -e $report/webhook-shipped.jsonl ]] || fail "a message came from the shipped rules while all is healthy"
say "all $rule_count rules see data and are silent, with the shipped times too"

# Every query of every dashboard must find something in the running stack.
jq -r '.title as $board | .. | objects | select(has("targets")) | .title as $t | .targets[] | [$board, $t, .expr] | @tsv' \
    deploy/monitoring/dashboards/*.json > "$runtime/panels.tsv"
query_count=$(cat deploy/monitoring/dashboards/*.json | grep -c '"expr":')
((query_count > 0)) && [[ $(wc -l < "$runtime/panels.tsv") == "$query_count" ]] || fail "not every query of the dashboards is read"
while IFS=$'\t' read -r -u 3 board title query; do
    # @tsv has doubled the backslashes.
    query=${query//'\\'/'\'}
    query=${query//'$__rate_interval'/1m}
    query=${query//'$__range'/5m}
    query=$(sed -E 's/\$(\{)?[a-z_]+(\})?/.*/g' <<< "$query")
    found=$(grafana grafana "/api/datasources/proxy/uid/victoriametrics/api/v1/query?query=$(jq -rn --arg q "$query" '$q | @uri')" |
        jq '.data.result | length')
    ((found > 0)) || fail "$board: the panel \"$title\" shows nothing: $query"
done 3< "$runtime/panels.tsv"
say "all $query_count queries of the dashboards find data"

# One slow engine among fast ones: 3 of 403 books each second, too few to make
# out in a sum. The stack is too small for this, so the numbers are made up.
at=$(($(date +%s) - 60))
telemetry=$(awk -v at="$at" 'BEGIN {
    n = split("0.005 1 2.5 5 +Inf", le, " ")
    for (t = 0; t <= 600; t += 15) for (i = 1; i <= n; i++) {
        printf "arb_engine_book_delay_seconds_bucket{instance=\"fast\",le=\"%s\"} %d %d000\n", le[i], 400 * t, at - 600 + t
        printf "arb_engine_book_delay_seconds_bucket{instance=\"slow\",le=\"%s\"} %d %d000\n", le[i], i < 4 ? 0 : 3 * t, at - 600 + t
    }}')
made_up() { dc exec -T victoriametrics-empty wget -qO- "$@"; }
made_up --post-data="$telemetry" http://127.0.0.1:8428/api/v1/import/prometheus
made_up --post-data= http://127.0.0.1:8428/internal/force_flush
late=$(awk '/uid: signals-late/ {rule = 1} rule && found {print; exit} rule && /expr: / {found = 1}' deploy/monitoring/grafana/rules.yaml)
# over QUERY prints the engines that are late.
over() {
    made_up "http://127.0.0.1:8428/api/v1/query?time=$at&query=$(jq -rn --arg q "$1" '$q | @uri')" |
        jq -r '.data.result | length as $n | map(select(.value[1] | tonumber > 1) | .metric.instance // "all") | "\($n) \(join(" "))"'
}
[[ $(over "$late") == "2 slow" ]] || fail "\"Signals late\" misses one slow engine of two: $(over "$late")"
[[ $(over "${late//, instance/}") == "1 " ]] || fail "the made-up engine is slow enough for a sum, so it proves nothing"
say "one slow engine of two is late"

# "Service down" in every state of a job, also those that the faults below do
# not make. The numbers are made up, each state at a time of its own.
# query_of UID prints the query of a rule in one line.
query_of() {
    awk -v uid="$1" '$0 ~ "uid: " uid "$" {rule = 1} rule && /refId: B/ {exit} found {print} rule && /expr: \|-/ {found = 1}' \
        deploy/monitoring/grafana/rules.yaml | xargs -d '\n' | tr -s ' ' | sed 's/^ //; s/ $//'
}
down=$(query_of service-down)
[[ $down == "$(jq -r '.panels[] | select(.title == "Services").targets[0].expr' deploy/monitoring/dashboards/overview.json)" ]] ||
    fail "the panel \"Services\" and the rule \"Service down\" differ"
# The state, EXPECTED_PROCESSES of each process that answers, "up" of each
# address, and whether the rule fires.
cat > "$runtime/states" << 'END'
two of two answer|2 2|1 1|no
one of two is gone|2|1|yes
one of two is stuck|2|1 0|yes
one of two is stuck, the setting left at 1|1|1 0|yes
one more during an upgrade is stuck|2 2|1 1 0|yes
one more during an upgrade answers|2 2 2|1 1 1|no
all are stuck||0 0|yes
all are gone|||yes
from two to three, the third is not there yet|3 3|1 1|yes
a version without the metric||1|no
END
made_up --post-data="$(awk -F '|' -v at="$at" '
    function show(name, list,  n, i, value) {
        n = split(list, value, " ")
        for (i = 1; i <= n; i++) printf "%s{job=\"api\",instance=\"%d\"} %d %d000\n", name, i, value[i], at - 900 * NR
    }
    {show("arb_expected_processes", $2); show("up", $3)}' "$runtime/states")" http://127.0.0.1:8428/api/v1/import/prometheus
made_up --post-data= http://127.0.0.1:8428/internal/force_flush
wrong='' row=0
while IFS='|' read -r -u 3 state _ _ want; do
    row=$((row + 1))
    got=$(made_up "http://127.0.0.1:8428/api/v1/query?time=$((at - 900 * row))&query=$(jq -rn --arg q "$down" '$q | @uri')" |
        jq -r '.data.result[] | select(.metric.job == "api") | if (.value[1] | tonumber) < 0 then "yes" else "no" end')
    printf '%s|%s|%s\n' "$state" "$want" "$got" >> "$report/service-down.txt"
    [[ $got == "$want" ]] || wrong+=" ($state)"
done 3< "$runtime/states"
[[ -z $wrong ]] || fail "\"Service down\" is wrong in these states:$wrong"
say "\"Service down\" is right in $row made-up states"

# "Clocks differ" in the same way. The state; for each process how many seconds
# its clock is ahead of the store, how long it took to answer, and how long ago
# that was ("-": a version without the metric); whether the rule fires.
clocks=$(query_of clocks-differ)
cat > "$runtime/clocks" << 'END'
one process only|0|0.01|0|no
one process only, far from the store|300|0.01|0|no
the same clock everywhere, far from the store|-300 -300 -300|0.01 0.01 0.01|0 0 0|no
one a little ahead|0 0.4 0|0.01 0.01 0.01|0 0 0|no
one ahead|0 0.7 0|0.01 0.01 0.01|0 0 0|yes
one behind|0 -0.7 0|0.01 0.01 0.01|0 0 0|yes
one behind that is slow to answer|0 -0.7 0|0.01 0.3 0.01|0 0 0|yes
the same clock, one slow to answer|0 0.9 0|0.01 0.9 0.01|0 0 0|no
one stopped two minutes ago|0 0 0|0.01 0.01 0.01|0 120 0|no
an old and a new process during an upgrade|0 - 0|0.01 0.01 0.01|0 0 15|no
END
made_up --post-data="$(awk -F '|' -v at="$at" '{
        n = split($2, ahead, " "); split($3, took, " "); split($4, ago, " ")
        for (i = 1; i <= n; i++) {
            t = at - 900 * NR - ago[i]
            if (ahead[i] != "-") printf "arb_clock_timestamp_seconds{job=\"api\",instance=\"%d\"} %.3f %d000\n", i, t + ahead[i], t
            printf "scrape_duration_seconds{job=\"api\",instance=\"%d\"} %s %d000\n", i, took[i], t
        }
    }' "$runtime/clocks")" http://127.0.0.1:8428/api/v1/import/prometheus
made_up --post-data= http://127.0.0.1:8428/internal/force_flush
wrong='' row=0
while IFS='|' read -r -u 3 state _ _ _ want; do
    row=$((row + 1))
    # An empty answer is wrong too: the rule would report that it cannot see.
    got=$(made_up "http://127.0.0.1:8428/api/v1/query?time=$((at - 900 * row))&query=$(jq -rn --arg q "$clocks" '$q | @uri')" |
        jq -r '.data.result[] | .value[1] | . + (if tonumber > 0.5 then " yes" else " no" end)')
    printf '%s|%s|%s\n' "$state" "$want" "$got" >> "$report/clocks-differ.txt"
    [[ ${got#* } == "$want" ]] || wrong+=" ($state)"
done 3< "$runtime/clocks"
[[ -z $wrong ]] || fail "\"Clocks differ\" is wrong in these states:$wrong"
dc rm -sf victoriametrics-empty > /dev/null 2>&1
say "\"Clocks differ\" is right in $row made-up states"

# --- the faults; those side by side do not disturb each other

sql() { dc exec -T postgres psql -X -v ON_ERROR_STOP=1 -At -U arb -d arb -c "$1"; }

# The first group. The key stays wrong until the shipped rule has fired too.
begin "API probe failed" "{}" "Service down" "{}" "No notifier leads" "{}" "Partition without exactly one owner" "{}" \
    "Venue silent" "{}" "Archive incomplete" "{}" "Old data not deleted" "{}" "Consumer backlog" "{}" "Clocks differ" "{}"
wrong_key=$since
probe_key wrong
dc up -d --no-deps api-behind >> "$report/compose-up.log" 2>&1
dc stop notifier s3 2> /dev/null
dc kill engine-b 2> /dev/null
dc pause market-data-okx 2> /dev/null
# The collector cleans the archive at its start and then every five minutes.
dc restart market-data 2> /dev/null
sql "BEGIN; LOCK TABLE arb.signal_events IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(60)" > /dev/null &
lock=$!
fires "API probe failed"
fires "Service down" '{"job":"notifier"}'
# One of two processes is gone, and one of two is stuck without the setting.
fires "Service down" '{"job":"arbitrage-engine"}'
fires "Service down" '{"job":"market-data"}'
fires "No notifier leads"
fires "Partition without exactly one owner" '{"partition":"synthetic_ETH"}' 0
fires "Venue silent" '{"exchange":"okx"}'
fires "Archive incomplete"
fires "Old data not deleted" '{"job":"market-data"}'
fires "Consumer backlog" '{"consumer":"history"}'
fires "Clocks differ"
dc rm -sf api-behind > /dev/null 2>&1
dc start notifier engine-b s3 2> /dev/null
dc unpause market-data-okx 2> /dev/null
# It lives in the network of the notifier, which is a new one now.
dc restart telegram 2> /dev/null
# The second group begins here, because the notifier looks at the rights only
# once a minute. No earlier fault can raise this alert, so there is no "begin".
rights_lost=$(now)
within 30 "the Telegram double does not answer" telegram rights '{"status":"administrator","can_post_messages":false,"can_invite_users":true,"can_restrict_members":true}'
resolves "No notifier leads"
resolves "Partition without exactly one owner"

# The rest of the second group. Telegram first refuses messages while the poll
# works, then it is gone.
link 9900002
begin "Messages do not arrive" "{}"
refusing=$since
refused 400 "Bad Request: refused by the test" failed
within 70 "the notifier does not notice that the bot lost its rights" rights_are 0
begin "Telegram does not answer" "{}"
telegram_gone=$since
dc stop telegram 2> /dev/null
# engine-b loses the database, but goes on for 60 s (OWNERSHIP_GRACE), while
# engine-a already has its asset.
begin "Partition without exactly one owner" "{}"
two_owners=$since
address=$(docker inspect "$(dc ps -q engine-b)" | jq -r '.[0].NetworkSettings.Networks[].IPAddress')
dc exec -T -u postgres postgres sh -c 'sed -i "1i host all all $1/32 reject" "$PGDATA/pg_hba.conf"' sh "$address"
sql "SELECT pg_reload_conf(), pg_sleep(1), (SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE client_addr = '$address')" > /dev/null
tool operator.env partitionctl handover synthetic_ETH engine-b engine-a > /dev/null
engine_a=$(docker inspect "$(dc ps -q arbitrage-engine)" | jq -r '.[0].NetworkSettings.Networks[].IPAddress'):8080
serves_eth() { dc exec -T victoriametrics wget -qO- "http://$engine_a/metrics" | grep -q '^arb_partition_serving{partition="synthetic_ETH"} 1'; }
within 30 "engine-a does not take the asset over" serves_eth
# The engines may no longer hear that a consumer missed signals. Written into
# the same file, because the container has that one and not its name.
nats_refused_only 0 dc || fail "NATS refuses a service although all rights are there"
begin "NATS refuses a service" "{}"
refused_by_nats=$since
sed 's/  subscribe: \["book.state.v1.\*", "engine.refresh.v1", /  subscribe: ["book.state.v1.*", /' deploy/nats/nats.conf > "$runtime/less.conf"
! cmp -s deploy/nats/nats.conf "$runtime/less.conf" || fail "the engine does not have the right that the test takes away"
cat "$runtime/less.conf" > "$runtime/nats.conf"
dc kill -s HUP nats 2> /dev/null
# engine_is VALUE: engine-a calls itself ready (1) or not (0).
engine_is() {
    dc exec -T victoriametrics wget -qO /dev/null "http://$engine_a/ready" 2> /dev/null || true
    dc exec -T victoriametrics wget -qO- "http://$engine_a/metrics" | grep -qx "arb_readiness_check_up{check=\"application\"} $1"
}
within 30 "an engine that may not listen is ready" engine_is 0
cat deploy/nats/nats.conf > "$runtime/nats.conf"
refusals=$(nats_refusals dc)
# The outage gives the right back: the engines subscribe again. It is early in
# this group, because it makes books late as well, and that must be over
# before the third group.
begin "Signals lost" "{}"
dc stop nats 2> /dev/null
sleep 20
dc start nats 2> /dev/null
fires "Signals lost"
within 30 "an engine that may listen again is not ready" engine_is 1
nats_refused_only "$refusals" dc || fail "NATS still refuses a service"
since=$refused_by_nats
fires "NATS refuses a service" '{"job":"arbitrage-engine","connection":"consumers"}'
since=$two_owners
fires "Partition without exactly one owner" '{"partition":"synthetic_ETH"}' 2
since=$refusing
fires "Messages do not arrive"
since=$telegram_gone
fires "Telegram does not answer"
since=$rights_lost
fires "Channel rights lost"
wait "$lock"
dc exec -T -u postgres postgres sh -c 'sed -i 1d "$PGDATA/pg_hba.conf"'
sql "SELECT pg_reload_conf()" > /dev/null
dc start telegram 2> /dev/null
resolves "Service down"
resolves "Venue silent"
resolves "Partition without exactly one owner"

since=$wrong_key
within 120 "the shipped rules do not reach the webhook" alert shipped firing "API probe failed"
say "fires with the shipped times: API probe failed"
probe_key "$key"

# The third group. The probe needs its key again: its requests are those that
# the API cannot answer.
begin "Service not ready" '{"job":"api","check":"postgres"}' "API errors" "{}" "Signals late" "{}"
dc stop postgres 2> /dev/null
docker update --cpus 0.01 "$(dc ps -q arbitrage-engine)" > /dev/null
fires "Service not ready" '{"job":"api","check":"postgres"}'
fires "API errors"
fires "Signals late" "$(jq -nc --arg i "$engine_a" '{instance: $i}')"
docker update --cpus "$(nproc)" "$(dc ps -q arbitrage-engine)" > /dev/null
dc start postgres 2> /dev/null
for title in "Service not ready" "API errors" "Signals late" "Signals lost" "API probe failed" \
    "Consumer backlog" "Archive incomplete" "Old data not deleted" "Telegram does not answer" "Messages do not arrive" \
    "Channel rights lost" "NATS refuses a service" "Clocks differ"; do
    resolves "$title"
done

while read -r -u 3 title; do
    [[ -n ${covered[$title]-} ]] || fail "no fault covers the rule \"$title\""
done 3< <(jq -r '.[].name' "$runtime/titles.json")
((${#covered[@]} == rule_count)) || fail "${#covered[@]} rules have fired, but there are $rule_count"
say "every rule has fired on its fault"

within 120 "the stack is not healthy at the end" all_quiet grafana-fast
all_resolved() { jq -es '[.[].alerts[]] | group_by(.fingerprint) | all(last.status == "resolved")' "$report/webhook-fast.jsonl" > /dev/null; }
within 60 "an alert is not resolved at the end" all_resolved
say "all is quiet again, and every alert is resolved"

docker inspect "$(dc ps -q victoriametrics)" | jq -e '.[0] | .RestartCount == 0 and (.State.OOMKilled | not)' > /dev/null ||
    fail "VictoriaMetrics ran out of memory"
{
    printf 'VictoriaMetrics, highest use in bytes, limit 384 MiB: '
    dc exec -T victoriametrics cat /sys/fs/cgroup/memory.peak
    # shellcheck disable=SC2046 # one ID each
    docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' $(dc ps -q)
} > "$report/memory.txt"

# At the start the store was not there yet. Here it goes away from rules that
# have data.
since=$(now)
dc stop victoriametrics 2> /dev/null
within 120 "a rule is silent when the store goes away" blind DatasourceError
say "every rule reports that the store has gone away"
say "PASS"
