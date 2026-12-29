# shellcheck shell=bash
# The scenarios of run.sh that change a running installation, with the commands
# of deploy/helm/README.md. Sourced after observe.sh; uses the variables and
# functions of run.sh. "version" is the newest migration of the repository.

STORES='app.kubernetes.io/name in (postgres,redis,nats,victoriametrics,s3)'
SERVICES='app.kubernetes.io/name in (api,arbitrage-engine,market-data,notifier,frontend,grafana,blackbox)'
PODS=17

# deploy CHART TAG DIRECTORY [ARG...] runs the command that installs and
# upgrades.
deploy() {
    chart_values "$1" "$2"
    helm upgrade --install "$1" "$3" --namespace arb -f "deploy/helm/$1/values-qa.yaml" "${values[@]}" \
        --wait --timeout 5m "${@:4}"
}
# must LOG COMMAND... ends the run when the command fails.
must() {
    "${@:2}" > "$report/$1.log" 2>&1 || { cat "$report/$1.log"; fail "$1"; }
}

now() { date -u +%Y-%m-%dT%H:%M:%SZ; }
database_version() { sql 'SELECT max(version_id) FROM public.goose_db_version WHERE is_applied'; }
# pods SELECTOR names the pods, to see whether they were replaced.
pods() { kubectl -n arb get pods -l "$1" -o json | jq -r '.items[] | .metadata.name + " " + .metadata.uid' | sort; }

# The cluster allows the connections of a new pod only after a moment. The
# services wait for that, so nothing may restart, now or later.
no_restarts() {
    local restarts
    restarts=$(kubectl -n arb get pods -o json | jq '[.items[].status.containerStatuses[]?.restartCount] | add')
    [[ $restarts == 0 ]] || { kubectl -n arb get pods; fail "$restarts restarts, none is accepted"; }
}

# check_pods TAG [NAME]: all pods are ready, those of the services from the
# images of TAG, and none restarted. The one pod of NAME may still be missing.
check_pods() {
    local expected=$PODS
    [[ -z ${2:-} ]] || expected=$((PODS - 1))
    kubectl -n arb get pods -o json | jq -e --arg tag ":$1" --arg late "${2:-}" --argjson pods "$expected" '
        [.items[] | select(.status.phase == "Running" and .metadata.labels["app.kubernetes.io/name"] != $late)]
        | length == $pods and all(.status.containerStatuses[0].ready)
        and ([.[].spec.containers[0].image | select(test("/(api|arbitrage-engine|market-data|notifier|frontend):"))]
            | length == 10 and all(endswith($tag)))
    ' > /dev/null || { kubectl -n arb get pods -o wide; fail "$PODS ready pods with the images $1 are expected${2:+, $2 may be missing}"; }
    no_restarts
}

# check_installation SINCE TAG VERSION [NAME]: both jobs ran after SINCE and in
# order, then every service started, and the database has the VERSION. NAME is
# that of check_pods.
check_installation() {
    local found
    kubectl -n arb get jobs,pods -o json > "$report/installation.json"
    jq -e --arg since "$1" '
        (.items | map(select(.kind == "Job")) | map({key: .metadata.name, value: .}) | from_entries) as $jobs
        | $jobs["provision-roles"].status.succeeded == 1 and $jobs.migrate.status.succeeded == 1
        and $jobs["provision-roles"].metadata.creationTimestamp >= $since
        and $jobs["provision-roles"].status.completionTime <= $jobs.migrate.status.startTime
        and all(.items[] | select(.kind == "Pod" and (.metadata.labels["app.kubernetes.io/name"]
                | IN("api", "arbitrage-engine", "market-data", "notifier", "frontend")));
            .metadata.creationTimestamp >= $jobs.migrate.status.completionTime)
    ' "$report/installation.json" > /dev/null || fail "the jobs did not run in order before the services"
    check_pods "$2" "${4:-}"
    found=$(database_version)
    [[ $found == "$3" ]] || fail "the database has version $found, not $3"
}

# epochs prints the partitions that an engine serves; epochs_rise BEFORE wants
# each of them under a higher epoch.
epochs() { sql 'SELECT partition, epoch FROM arb.partition_assignments WHERE session IS NOT NULL ORDER BY 1'; }
epochs_rise() {
    local after
    after=$(epochs)
    join -t '|' <(echo "$1") <(echo "$after") | awk -F '|' '$3 > $2 {rose++} END {exit rose != 3}' ||
        { printf '%s\n-- after --\n%s\n' "$1" "$after"; fail "the epochs of the 3 partitions did not rise"; }
}

# outages NAME SINCE prints how long each part was away under the traffic, and
# sets the variables away_*.
outages() {
    away_api=$(away "$traffic-api.txt")
    away_page=$(away "$traffic-page.txt")
    away_stream=$(stream_away "$traffic-stream.txt")
    away_postgres=$(away "$traffic-postgres.txt")
    away_collectors=$(collectors_away "$2")
    echo "seconds away, $1: API $away_api, page $away_page, stream $away_stream, market-data $away_collectors, PostgreSQL $away_postgres" |
        tee -a "$report/outages.txt"
}
# unnoticed: no request failed twice, the stream came back at once, and
# market-data missed no more than its restart.
unnoticed() { [[ $away_api == 0.0 && $away_page == 0.0 ]] && below "$away_stream" 5 && below "$away_collectors" 10; }
below() { awk -v a="$1" -v b="$2" 'BEGIN {exit !(a + 0 < b + 0)}'; }

# next_chart DIRECTORY FROM VERSION copies the chart FROM, with its links
# resolved, and adds the migration VERSION from standard input.
next_chart() {
    cp -rL "$2" "$1"
    cat > "$1/files/migrations/$(printf '%05d' "$3")_qa.sql"
}

upgrade_with_a_migration() {
    local before stores since seconds
    next_chart "$runtime/chart-next" deploy/helm/arb $((version + 1)) <<'END'
-- +goose Up
CREATE TABLE arb.qa_next (id int PRIMARY KEY);
-- +goose Down
DROP TABLE arb.qa_next;
END
    before=$(epochs)
    stores=$(pods "$STORES")
    data_save
    traffic_start upgrade
    since=$(now) seconds=$(date +%s)
    must upgrade deploy arb "$next" "$runtime/chart-next"
    traffic_stop
    check_installation "$since" "$next" $((version + 1))
    [[ $(pods "$STORES") == "$stores" ]] || fail "the upgrade of the services replaced a store"
    epochs_rise "$before"
    outages "upgrade" "$seconds"
    unnoticed || fail "users noticed the upgrade"
    data_check upgrade
}

broken_migration() {
    local services since seconds log=$report/broken-migration.log
    next_chart "$runtime/chart-broken" "$runtime/chart-next" $((version + 2)) <<'END'
-- +goose Up
CREATE TABLE arb.qa_later (id int PRIMARY KEY);
SELECT id FROM arb.no_such_table;
-- +goose Down
DROP TABLE arb.qa_later;
END
    services=$(pods "$SERVICES")
    data_save
    traffic_start broken-migration
    seconds=$(date +%s)
    # Other images, so that a service that Helm touched would be replaced.
    ! deploy arb "$tag" "$runtime/chart-broken" > "$log" 2>&1 || fail "the upgrade succeeded with a broken migration"
    grep -q 'no_such_table.*does not exist' "$log" || { cat "$log"; fail "Helm does not show the error"; }
    [[ $(helm -n arb status arb -o json | jq -r .info.status) == failed ]] || fail "the release is not marked as failed"
    [[ $(kubectl -n arb logs job/migrate --all-containers) == *no_such_table* ]] || fail "the log of the job does not show the error"
    [[ $(pods "$SERVICES") == "$services" ]] || fail "the failed upgrade replaced a pod"
    check_pods "$next"
    [[ $(database_version) == $((version + 1)) && $(sql "SELECT to_regclass('arb.qa_later') IS NULL") == t ]] ||
        fail "the broken migration left something in the database"

    # The same command again, with the cause corrected.
    next_chart "$runtime/chart-corrected" "$runtime/chart-next" $((version + 2)) <<'END'
-- +goose Up
CREATE TABLE arb.qa_later (id int PRIMARY KEY);
-- +goose Down
DROP TABLE arb.qa_later;
END
    since=$(now)
    must repeated-upgrade deploy arb "$tag" "$runtime/chart-corrected"
    traffic_stop
    check_installation "$since" "$tag" $((version + 2))
    outages "failed upgrade and its repetition" "$seconds"
    unnoticed || fail "users noticed the failed upgrade or its repetition"
    data_check broken-migration
}

# working RELEASE prints the last revision before the current one that worked.
# "helm rollback" without a revision would also take one that failed.
working() {
    helm -n arb history "$1" -o json | jq -e '[.[:-1][] | select(.status | IN("deployed", "superseded"))] | last.revision'
}

roll_back_the_services() {
    local revision seconds
    revision=$(working arb)
    data_save
    traffic_start rollback
    seconds=$(date +%s)
    must rollback helm -n arb rollback arb "$revision" --wait --timeout 5m
    traffic_stop
    check_pods "$next"
    [[ $(database_version) == $((version + 2)) ]] || fail "the rollback changed the database"
    outages "rollback of the services" "$seconds"
    unnoticed || fail "users noticed the rollback"
    data_check rollback
}

# A rollback runs no jobs, so the job and the SQL of the newest version are
# still in the cluster.
migrate_down() {
    kubectl -n arb get job migrate -o json | jq --arg version "$version" -f deploy/helm/migrate-down.jq |
        kubectl -n arb create -f - > /dev/null
    kubectl -n arb wait --for=condition=complete job/migrate-down --timeout=60s > /dev/null ||
        { kubectl -n arb logs job/migrate-down --all-containers; fail "migrate-down"; }
    kubectl -n arb delete job migrate-down > /dev/null
    [[ $(database_version) == "$version" ]] || fail "the database did not go back to version $version"
    check_pods "$next"
    data_check migrate-down
}

roll_back_a_store() {
    local seconds log=$report/broken-store.log
    data_save
    traffic_start store
    seconds=$(date +%s)
    ! deploy arb-stores "$tag" deploy/helm/arb-stores --timeout 20s \
        --set-string images.postgres=arb-qa.invalid/postgres:missing > "$log" 2>&1 || fail "the upgrade succeeded without the image"
    grep -q 'StatefulSet/arb/postgres not ready' "$log" || { cat "$log"; fail "Helm does not name the store"; }
    # Without --wait: Kubernetes does not replace the pod of a StatefulSet that
    # never became ready, so it has to be deleted.
    must rollback-store helm -n arb rollback arb-stores "$(working arb-stores)"
    kubectl -n arb delete pod postgres-0 > /dev/null
    kubectl -n arb rollout status statefulset/postgres --timeout=2m > /dev/null
    traffic_stop
    check_pods "$next"
    outages "missing image of PostgreSQL" "$seconds"
    below 0 "$away_postgres" || fail "PostgreSQL was never away, so the rollback proves nothing"
    below "$away_postgres" 60 || fail "PostgreSQL was away for 60 s or more"
    below "$away_api" "$(awk -v s="$away_postgres" 'BEGIN {print s + 15}')" ||
        fail "the API needed 15 s or more to notice that PostgreSQL is back"
    data_check store
}

# database_accepts FILE: PostgreSQL accepts the login in a file of the
# credentials directory.
database_accepts() {
    # shellcheck disable=SC2016 # expanded in the pod
    sed 's/^[A-Z_]*=//; s/@postgres:/@127.0.0.1:/' "$1" |
        kubectl -n arb exec -i postgres-0 -- sh -c 'read -r dsn && psql -X -A -t -c "SELECT 1" "$dsn"' > /dev/null 2>&1
}

# archive_answers FILE prints the status that SeaweedFS gives to the key in
# s3.env of the credentials directory.
archive_answers() {
    sed -n 's/^AWS_ACCESS_KEY_ID=//p; s/^AWS_SECRET_ACCESS_KEY=//p' "$1" | paste -sd : | sed 's/.*/user = "&"/' |
        kubectl -n arb exec -i s3-0 -- curl -s -K - -o /dev/null -w '%{http_code}\n' \
            --aws-sigv4 aws:amz:us-east-1:s3 'http://127.0.0.1:8333/arb-archive?list-type=2&max-keys=1'
}

# archive_complete waits until each collector stored a segment, and wants none
# to be lost since its start.
archive_complete() {
    local ip status
    for _ in {1..80}; do
        status=$(for ip in $(kubectl -n arb get pods -l app.kubernetes.io/name=market-data -o 'jsonpath={.items[*].status.podIP}'); do
            docker exec "$node" wget -q -O - "http://$ip:8080/v1/archive/status"
        done | jq -s '[.[].markets[]]')
        jq -e 'length == 5 and all(.written > 0)' <<< "$status" > /dev/null || { sleep 1; continue; }
        jq -e 'all(.failed == 0 and .dropped == 0 and .incomplete_ms == 0)' <<< "$status" > /dev/null || break
        return 0
    done
    jq -c '.[]' <<< "$status"
    fail "the archive is not complete"
}

# nats_refuses_nobody: every service has the rights it needs. The check of the
# network policies sends an empty line from the node to every port, for NATS a
# login without a key. A service cannot do that: it does not start without one.
nats_refuses_nobody() {
    kubectl -n arb logs nats-0 > "$report/nats.log"
    grep -q 'Server is ready' "$report/nats.log" || fail "the log of NATS is not complete"
    ! grep -E 'Violation|authentication error - ' "$report/nats.log" || fail "NATS refuses a service"
}

# nats_keys_are ACCEPTED REFUSED logs in to NATS with the keys of the
# credentials directories, several with a colon between them. "kubectl
# port-forward" ends when NATS resets one connection, as it may do after a
# refused login, so it is started again until the check is over. The test does
# not count a connection that failed as an answer.
nats_keys_are() {
    local forward result=0
    : > "$report/port-forward-nats.log"
    (
        trap 'kill "$!" 2> /dev/null; exit' TERM
        while :; do
            ( exec_kubectl -n arb port-forward --address 127.0.0.1 pod/nats-0 "$database_port:4222" ) &
            wait "$!" || true
            sleep 0.2
        done
    ) >> "$report/port-forward-nats.log" 2>&1 &
    forward=$!
    pids+=("$forward")
    for _ in {1..50}; do
        ! grep -q '^Forwarding' "$report/port-forward-nats.log" || break
        sleep 0.2
    done
    NATS_URL=nats://127.0.0.1:$database_port NATS_ACCEPTED=$1 NATS_REFUSED=$2 \
        go test -count=1 -v -run '^TestKeys$' ./internal/qaproc/ > "$report/nats-keys.log" 2>&1 || result=1
    grep -q '^--- PASS: TestKeys' "$report/nats-keys.log" || result=1
    kill "$forward"
    unset 'pids[-1]' # the traffic goes on
    ((result == 0)) || { cat "$report/nats-keys.log"; fail "NATS accepts other keys than it should"; }
}

# nats_state NAME saves the state of the consumers and the connections, in case
# a consumer does not go on after the restart. It decides nothing.
nats_state() {
    local ip page
    ip=$(kubectl -n arb get pod nats-0 -o 'jsonpath={.status.podIP}')
    for page in 'jsz?consumers=true' connz; do
        docker exec "$node" wget -q -T 5 -O - "http://$ip:8222/$page" > "$report/nats-$1-${page%%\?*}.json" ||
            echo "note: no $page of NATS after $1"
    done
}

change_the_passwords() {
    local old=$runtime/credentials new=$runtime/credentials-new since seconds name state
    (umask 077 && mv "$(deploy/compose/init-credentials.sh)" "$new")
    # As in the guide: the address for alerts and the key of the probe stay.
    cp "$old/grafana.env" "$new/"
    cp "$old/probe/api-key" "$new/probe/"
    note_credentials "$new"
    data_save
    traffic_start passwords
    seconds=$(date +%s)
    # NATS knows the old and the new keys while the services change.
    deploy/helm/nats-secret.sh "$new" "$old" | kubectl -n arb apply --server-side -f - >> "$report/secrets.log"
    must both-nats-keys deploy arb-stores "$tag" deploy/helm/arb-stores
    nats_keys_are "$old:$new" ""
    nats_state both-keys
    deploy/helm/create-secrets.sh "$new" "$old" | kubectl -n arb apply --server-side -f - >> "$report/secrets.log"
    deploy/helm/password-sql.sh "$new" |
        kubectl -n arb exec -i postgres-0 -- psql -X -q -v ON_ERROR_STOP=1 -h /var/run/postgresql -U arb -d arb
    since=$(now)
    must passwords-arb deploy arb "$next" deploy/helm/arb
    deploy/helm/nats-secret.sh "$new" | kubectl -n arb apply --server-side -f - >> "$report/secrets.log"
    must passwords-arb-stores deploy arb-stores "$tag" deploy/helm/arb-stores
    { sleep 5; nats_state new-keys; } & # while traffic_stop waits
    state=$!
    traffic_stop
    wait "$state" || true
    for name in "$old" "$new"; do
        sed -n 's|^POSTGRES_PASSWORD=\(.*\)|POSTGRES_DSN=postgres://arb:\1@postgres:5432/arb?sslmode=disable|p' \
            "$name/postgres.env" > "$name/superuser.env"
    done
    for name in superuser database api notifier operator migrate; do
        database_accepts "$new/$name.env" || fail "the new password of $name.env is refused"
        ! database_accepts "$old/$name.env" || fail "the old password of $name.env still works"
    done
    [[ $(archive_answers "$new/s3.env") == 200 ]] || fail "SeaweedFS refuses the new key"
    [[ $(archive_answers "$old/s3.env") == 403 ]] || fail "SeaweedFS does not refuse the old key"
    nats_refuses_nobody
    nats_keys_are "$new" "$old"
    check_pods "$next"
    outages "new passwords" "$seconds"
    below "$away_api" 60 || fail "the API was away for 60 s or more"
    # Here because the first segments take up to a minute anyway.
    monitoring_works
    archive_complete
    data_check passwords
}

# log_in prints the status of a login with the account of scenario 2. An answer
# other than 200 is kept, as it shows who gave it: the API writes JSON.
log_in() {
    local status
    status=$(curl -s --max-time 10 -D "$runtime/login-headers" -o "$runtime/login-body" -w '%{http_code}\n' --noproxy '*' --cacert "$runtime/tls.crt" \
        --resolve "arb.localhost:$https_port:127.0.0.1" -H 'Content-Type: application/json' \
        --data "@$runtime/member.json" "https://arb.localhost:$https_port/v1/auth/login") || true
    [[ $status == 200 ]] || cat "$runtime"/login-{headers,body} 2> /dev/null | grep -vi '^set-cookie:' > "$report/failed-login.txt" || true
    echo "$status"
}

reinstall() {
    local before claims left since status asked
    # list_claims names each volume claim with the volume behind it.
    list_claims() { kubectl -n arb get pvc -o json | jq -r '.items[] | .metadata.name + " " + .spec.volumeName' | sort; }
    before=$(epochs)
    claims=$(list_claims)
    [[ $(wc -l <<< "$claims") == 4 ]] || fail "4 volume claims are expected"
    data_save
    # The services first, so that the engines can release their partitions.
    must uninstall-arb cluster_uninstall arb
    kubectl -n arb wait pod -l "$SERVICES" --for=delete --timeout=90s > /dev/null
    # Assigned first, because a command that fails also prints nothing.
    left=$(epochs)
    [[ -z $left ]] || fail "an engine did not release its partitions: $left"
    must uninstall-arb-stores cluster_uninstall arb-stores
    kubectl -n arb wait pod -l "$STORES" --for=delete --timeout=150s > /dev/null
    left=$(helm -n arb list --short)
    [[ -z $left ]] || fail "a release is left: $left"
    left=$(list_claims)
    [[ $left == "$claims" ]] || fail "the uninstallation removed a volume"
    since=$(now)
    must reinstall-arb-stores deploy arb-stores "$tag" deploy/helm/arb-stores
    must reinstall-arb deploy arb "$tag" deploy/helm/arb
    check_installation "$since" "$tag" "$version"
    epochs_rise "$before"
    # Traefik learns of the new pods a moment after Helm sees that they are
    # ready, and until then answers 503 itself.
    asked=${EPOCHREALTIME/./}
    wait_for_answer /v1/clock 200 30 || {
        log_in > /dev/null
        fail "the ingress does not reach the API within 30 s; the login then: failed-login.txt"
    }
    echo "the ingress reaches the API $(((${EPOCHREALTIME/./} - asked) / 1000)) ms after the installation"
    status=$(log_in)
    [[ $status == 200 ]] || fail "the account of scenario 2 gets $status at the login; see failed-login.txt"
    data_check reinstall
}
