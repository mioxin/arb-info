# Helm charts

Two charts install the system on Kubernetes, in one namespace:

| Chart | Contents | Install |
| --- | --- | --- |
| `arb-stores` | PostgreSQL, Redis, NATS, VictoriaMetrics, SeaweedFS and the rule that closes the namespace | First |
| `arb` | The four services, the web page, the ingress, the jobs that create database roles and tables, and Grafana with the probe of the API | Second |

`make qa-k8s` installs both on a throwaway cluster and checks them, see [Checks](#checks). There is no backup yet (#47), and only synthetic market data.

## What the cluster needs

- Kubernetes 1.34 or later. The checks run on 1.36.
- **A network plugin that enforces NetworkPolicy.** Without one the policies are accepted and do nothing: every pod of the cluster can then read and delete the archive in SeaweedFS and connect to Redis without a password.
- Traefik 3 as ingress controller, with an entry point `websecure` for HTTPS. The charts use its resource `Middleware` for the [security headers](../../docs/decisions/web.md#production-ingress-stage-11) of the page and the API.
- Traefik must see the address of the client. If its Service is reached through the nodes, set `externalTrafficPolicy: Local`. Otherwise all users share one login limit.
- A storage class for volumes that one node mounts (`ReadWriteOnce`).
- Memory: the pods request 2 GiB and may use up to 4.8 GiB, with two engines and three venues.
- Images that the nodes can download without a login. The charts have no setting for a registry password.

On your machine: Helm 4, `kubectl`, `jq`, OpenSSL and Go; for the images also Docker, Node.js and npm. Take the versions of [the build guide](../../docs/build.md).

## Install

Run everything in the root of the repository. Name the cluster in every command, so that nothing reaches another one by accident:

```sh
CONTEXT=...      # a name from: kubectl config get-contexts
NAMESPACE=arb
```

**1. Images.** Build the programs, the page and six images, and push them to your registry:

```sh
CGO_ENABLED=0 GOOS=linux go build -trimpath -o build/ ./cmd/...
(cd frontend && npm ci && npm run build)
for service in api arbitrage-engine market-data notifier; do
    docker build --build-arg SERVICE=$service --tag REGISTRY/$service:VERSION .
done
docker build --tag REGISTRY/frontend:VERSION frontend
docker build --tag REGISTRY/nats:VERSION deploy/nats
```

`docker push` prints the digest of each image. The charts accept images by digest only (`REGISTRY/api@sha256:…`), so that an installation cannot change by itself.

**2. Namespace.** The label makes the cluster refuse pods that could run as root:

```sh
kubectl --context "$CONTEXT" create namespace "$NAMESPACE"
kubectl --context "$CONTEXT" label namespace "$NAMESPACE" pod-security.kubernetes.io/enforce=restricted
```

**3. Secrets.** Create the passwords once. The database keeps them until you [change them](#change-the-passwords). After the first command, write the address that gets the alerts into `grafana.env` in the new directory (`ALERT_WEBHOOK_URL`, see [the operator guide](../../docs/guides/operator.md#monitoring)). You can also do this later:

```sh
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
deploy/helm/create-secrets.sh "$ARB_LOCAL_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" apply --server-side -f -
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" create secret tls arb-tls --cert tls.crt --key tls.key
```

| Secret | Read by |
| --- | --- |
| `arb-postgres` | PostgreSQL and the job `provision-roles` |
| `arb-migrate` | The job `migrate` |
| `arb-engine`, `arb-api`, `arb-notifier`, `arb-market-data` | The service of that name: its login to the database, its key for NATS, or both |
| `arb-nats` | NATS: the public keys of [its users](../../docs/architecture/data.md#who-may-do-what-in-nats). Not secret |
| `arb-s3` | SeaweedFS and `market-data` |
| `arb-grafana` | Grafana: the password of `admin` and the address for alerts |
| `arb-probe` | The probe: its API key. Missing until [you add it](#monitoring), which `create-secrets.sh` says |
| The TLS certificate | Traefik |

**Keep the directory.** It lies in `/tmp`, where a restart of your machine can delete the only copy. Move it to a safe place and set `ARB_LOCAL_ENV_DIR` to the new path; step 6 needs it.

`create-secrets.sh` only prints. No service gets the logins of the operator for the database and for NATS. **Restrict who may read the Secret `arb-postgres`:** it holds the passwords of the operator and of the superuser, because the job `provision-roles` needs them.

**4. Values.** Write the values that `values-staging.yaml` leaves open into two files of your own, `my-stores.yaml` and `my-arb.yaml`. They hold no secrets.

`ingress.podNetwork` is the range of all pod addresses. Ask whoever runs the cluster, and compare it with the column `IP` of `kubectl --context "$CONTEXT" get pods --all-namespaces -o wide`. If it is wrong, all users share one login limit.

**5. Charts:**

```sh
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" upgrade --install arb-stores deploy/helm/arb-stores \
    -f deploy/helm/arb-stores/values-staging.yaml -f my-stores.yaml --wait --timeout 5m
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" upgrade --install arb deploy/helm/arb \
    -f deploy/helm/arb/values-staging.yaml -f my-arb.yaml \
    --set-file topology=TOPOLOGY.json --set-file partitions=PARTITIONS.json \
    --set-file feeds.binance=FEEDS-BINANCE.json --set-file feeds.okx=FEEDS-OKX.json \
    --wait --timeout 5m
```

Always pass `--wait`: without it Helm reports success before the pods run. [Files](../../docs/reference/files.md) describes the JSON files.

A cluster allows the connections of a new pod only after a moment. The services that need NATS at their start wait up to 10 seconds for that and log `NATS not reachable yet`. A restart in the first seconds is therefore a sign of a problem.

**6. First admin.** `accessctl` runs on your machine and reaches the database through `kubectl`:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" port-forward pod/postgres-0 15432:5432 &
POSTGRES_DSN=$(sed -n 's/^POSTGRES_DSN=//p' "$ARB_LOCAL_ENV_DIR/api.env" | sed 's/@postgres:5432/@127.0.0.1:15432/') \
    build/accessctl invite -role admin -grants api,bot,channel -ttl 1h
```

Register with the invitation on the web page. `partitionctl` works the same way with `operator.env`. Stop the port forwarding afterwards.

**7. Monitoring.** It runs already, but the probe needs a key: go on with the next section.

## Monitoring

VictoriaMetrics collects the metrics of all services, a probe (`blackbox`) asks the API for the signals every 30 seconds, and Grafana shows dashboards and sends alerts. The files are those of Compose, in `deploy/monitoring/`. The [operator guide](../../docs/guides/operator.md#monitoring) says what to know about them, the [runbooks](../../docs/operations/runbooks.md#alerts) what each alert means.

**Give the probe a key.** Until then the alert "API probe failed" is right to fire. On the web page, create an API key for it alone, with the scope `read`, by an account that stays. Write it into the credentials directory and create the Secrets again; those that did not change stay as they are:

```sh
read -rs KEY    # paste the key and press Enter
printf '%s' "$KEY" > "$ARB_LOCAL_ENV_DIR/probe/api-key"; unset KEY
deploy/helm/create-secrets.sh "$ARB_LOCAL_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" apply --server-side -f -
```

The probe has the key within about two minutes, without a restart. A new key later goes the same way.

**Look at Grafana.** No pod can connect to it, and it has no address outside of the cluster. Forward its port, open `http://127.0.0.1:3000` and log in as `admin` with the password from `grafana.env`:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" port-forward deployment/grafana 3000:3000
```

**Change the address for alerts:** change `grafana.env`, create the Secrets as above and run the upgrade of `arb` from step 5. Grafana reaches public IPv4 addresses only. If the receiver has a private address, set `alertReceiver` as well.

**Without Grafana and the probe:** set `monitoring: false` and run the upgrade of `arb`. No service depends on them. Nobody sends alerts then; VictoriaMetrics goes on collecting.

**If only Grafana or the probe does not start,** the services are installed and run, but `helm upgrade --wait` ends after its timeout with `resource Deployment/arb/grafana not ready`, and `helm list` shows `failed`. Look at the pods and at the log:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get pods
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" logs deployment/grafana
```

Correct the cause and run the same upgrade again. If that takes longer, run it with `monitoring: false`: the release is `deployed` again, without alerts. Do not roll back for this alone, because the services are fine.

**An installation from before the monitoring** has no `grafana.env`. Add the file and the directory `probe` as [the operator guide](../../docs/guides/operator.md#monitoring) shows, create the Secrets as above, then upgrade both charts. Without the Secret `arb-grafana` Grafana does not start.

## Values

The schema of each chart refuses unknown names and missing values.

| `arb-stores` | Default | Meaning |
| --- | --- | --- |
| `images.nats` | Required | Your NATS image |
| `images.postgres`, `redis`, `victoriametrics`, `s3` | As in `compose.yaml` | Published images |
| `dns` | Pods `k8s-app: kube-dns` in `kube-system` | Where the pods find the DNS of the cluster, see [Who may connect](#who-may-connect) |
| `storage.className` | Required | Storage class of all volumes |
| `storage.postgres`, `nats`, `victoriametrics`, `s3` | 20, 5, 5 and 10 `Gi` | Size of each volume. Kubernetes does not let an upgrade change it |

| `arb` | Default | Meaning |
| --- | --- | --- |
| `images.api`, `engine`, `marketData`, `notifier`, `frontend` | Required | Your images |
| `images.provisionRoles`, `migrate` | As in `compose.yaml` | PostgreSQL client and Goose |
| `images.grafana`, `blackbox` | As in `deploy/compose/monitoring.yaml` | Published images |
| `monitoring` | `true` | Grafana with its alerts, and the probe. See [Monitoring](#monitoring) |
| `engines` | `engine-a`, `engine-b` | One engine for each name. The partitions file uses the same names |
| `ingress.host` | Required | Host name of the page and the API |
| `ingress.tlsSecret` | Required | Secret with the certificate |
| `ingress.className` | `traefik` | Ingress class |
| `ingress.controller.namespace`, `podLabels` | `kube-system`, `app.kubernetes.io/name: traefik` | The only pods that may connect to the API and the page |
| `ingress.podNetwork` | Required | Network of the pods (CIDR). The API believes `X-Forwarded-For` from it, and Grafana may not connect to it |
| `ingress.hstsSeconds` | 2592000 (30 days) | For so long after a visit a browser opens the host over HTTPS only, and nobody can continue past an invalid certificate. On by default, because the application works over HTTPS only: the Ingress has no route for plain HTTP, and browsers get the session cookie with `Secure`. `0` switches it off, and browsers forget it at their next visit. [More reasons](../../docs/decisions/web.md#production-ingress-stage-11) |
| `dns` | As in `arb-stores` | The same setting for the pods of this chart |
| `privateNetworks` | None | Further networks (CIDR) that Grafana must not reach, for example public addresses of your own |
| `alertReceiver` | Empty | Network (CIDR) of the receiver of alerts, if its address is private |
| `topology`, `partitions` | Required | JSON files, with `--set-file` |
| `feeds.<venue>` | At least one | JSON file. Each venue gets its own `market-data` |

## Who may connect

Everything that is not in this table is refused, in both directions: a pod accepts no other connection, and opens no other one. `make qa-k8s` tries every pair inside the namespace, and every port from one pod in another namespace.

| To | From |
| --- | --- |
| PostgreSQL 5432 | engine, API, notifier, `provision-roles`, `migrate` |
| Redis 6379 | engine, API |
| NATS 4222 | engine, `market-data`, notifier |
| NATS 8222 (state) | engine, `market-data`, notifier, API |
| VictoriaMetrics 8428 | `market-data`, Grafana |
| SeaweedFS 8333 (S3) | `market-data` |
| API 8080 | Traefik, VictoriaMetrics, the probe |
| Page 8080 | Traefik |
| Engine, `market-data`, notifier 8080 | VictoriaMetrics |
| Probe 9115 | VictoriaMetrics |
| Grafana 3000 | Nobody |
| DNS of the cluster | All but the stores and the page. VictoriaMetrics may, it looks for the services |
| Internet, IPv4 over TCP | Grafana, for its alerts. Not to private networks |

The nodes can always connect, because Kubernetes checks the pods from there. With many network plugins a pod with `hostNetwork` counts as its node, so it can reach SeaweedFS too.

**`market-data` and the notifier have no access to the internet,** because the charts have synthetic prices only and no setting for Telegram. The rule for the venues comes with the real prices (#96), the one for Telegram with that setting. [ADR 0066](../../docs/adr/0066-outgoing-connections.md) has the reasons.

**The DNS of your cluster may be elsewhere.** The rules expect its pods in `kube-system` with the label `k8s-app: kube-dns`, as in most clusters. Otherwise, or with a cache on each node, no service finds its stores. Set `dns` in both charts then, for example for a cache:

```yaml
dns:
  - ipBlock: {cidr: 169.254.20.10/32}
  - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}
    podSelector: {matchLabels: {k8s-app: kube-dns}}
```

The port is always 53. If the DNS pods of your cluster listen on another one, the templates need a change, because many network plugins compare the port of the pod.

**What a missing rule looks like.** The target seems to be away: `connection refused` at once with k3s, a timeout with many other plugins, and an error with the word `lookup` when the DNS is refused. The service does not become ready, and `helm upgrade --wait` ends after its timeout. A new connection needs a rule at both ends: in `arb/templates/egress.yaml`, or beside the workload for Grafana, the probe, the jobs and VictoriaMetrics, and in the policy of the target.

**A new pod is limited only after a moment.** That is how k3s enforces policies; other network plugins may not have this gap. On the test cluster the first attempt reached a forbidden port in 6 of 6 starts, and the next one, 0.05 seconds later, in none. Allowed connections worked after 0.05 to 0.06 seconds, so they may fail at first, and every service tries again.

**Check once that your cluster enforces the policies.** This asks a port of SeaweedFS that nobody may reach, from a pod in the namespace `default`, and then the API server of the cluster from SeaweedFS, which may connect to nothing:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec s3-0 -- \
    curl -s -m 5 -o /dev/null http://127.0.0.1:9333/ && echo 'SeaweedFS answers'
S3_IP=$(kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get pod s3-0 -o jsonpath='{.status.podIP}')
kubectl --context "$CONTEXT" --namespace default run policy-check --rm -i --restart=Never \
    --image=curlimages/curl:8.17.0 --command -- sh -c "
        curl -sk -m 5 -o /dev/null https://kubernetes.default && echo 'the network works'
        curl -s -m 5 -o /dev/null http://$S3_IP:9333/
        case \$? in 0) echo 'THE PORT IS OPEN' ;; 7|28) echo 'the port is closed' ;; *) echo 'NOT CHECKED' ;; esac"
API_IP=$(kubectl --context "$CONTEXT" --namespace default get service kubernetes -o jsonpath='{.spec.clusterIP}')
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec s3-0 -- sh -c "
    curl -sk -m 5 -o /dev/null https://$API_IP
    case \$? in 0) echo 'THE WAY OUT IS OPEN' ;; 7|28) echo 'the way out is closed' ;; *) echo 'NOT CHECKED' ;; esac"
```

The answer must be four lines: `SeaweedFS answers`, `the network works`, `the port is closed` and `the way out is closed`. Any other answer means that the rule was not shown to work.

## Upgrade

Build and push the new images, change their digests in your values files, and run the two commands of step 5 again from the checkout of the new version. `arb` first runs its jobs, `provision-roles` and `migrate`, and then replaces the pods.

**From a version without users in NATS,** first add the keys to your credentials directory and create the Secrets again. Then run both commands of step 5 right after each other, `arb-stores` first. From the restart of NATS until the new services run, the old ones are refused and no signals arrive:

```sh
deploy/nats/create-keys.sh "$ARB_LOCAL_ENV_DIR"
deploy/helm/create-secrets.sh "$ARB_LOCAL_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" apply --server-side -f -
```

To go back over this border, roll back `arb-stores` first and then `arb`. The checks do not cover this upgrade.

**Always upgrade both charts, `arb-stores` first.** The new `arb` limits outgoing connections, and the new `arb-stores` has the rule with which VictoriaMetrics reaches the services. With the new `arb` and the old `arb-stores` the metrics are missing, and the alerts "Service down" and `DatasourceNoData` come; signals go on. The same happens for a moment when you go back and `arb-stores` is first.

A migration changes the database while the previous version still runs. If the old services cannot work with the new tables, stop them before the upgrade.

`make qa-k8s` measures how long each part is away on a cluster of one node with little data. Expect more on yours:

| Change | API | Page | Stream of a client | `market-data` | PostgreSQL |
| --- | --- | --- | --- | --- | --- |
| Upgrade or rollback of `arb` | 0 | 0 | Reconnects within 1 s | 3 to 4 s | 0 |
| A migration fails, then the corrected upgrade | 0 | 0 | Reconnects within 1 s | 3 to 4 s | 0 |
| New passwords, both charts | 0 to 7 s | 0 | Reconnects within 1 s | 3 to 4 s | 0 |

For the API and the page, 0 means that no request failed together with one retry.

**A store that cannot start is away until you act.** Each store has one pod, and Kubernetes stops the old one before it starts the new one. With the commands of step 5, Helm waits 5 minutes before it reports the failure. PostgreSQL is away for all that time, the API answers 503, and after 60 seconds the engines stop calculating. So watch the pods in a second terminal whenever you upgrade `arb-stores`:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get pods --watch
```

If a store shows `ImagePullBackOff`, `ErrImagePull` or `CrashLoopBackOff`, do not wait for Helm. Press Ctrl-C and [free the store](#free-a-store-that-cannot-start). In the test, where Helm gives up after 20 seconds, PostgreSQL was back 2 to 3 seconds after that, the API another 3 to 5 seconds later, and clients of the stream up to 30 seconds later.

## When an installation or upgrade fails

Helm marks the release as `failed` and changes nothing back. `make qa-k8s` runs these steps for a broken migration and for a missing PostgreSQL image.

1. See what failed:

   ```sh
   helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" status arb
   kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get pods
   ```

2. **A job failed** (`provision-roles` or `migrate`): the services were not touched and the previous version keeps running. The job stays until the next attempt:

   ```sh
   kubectl --context "$CONTEXT" --namespace "$NAMESPACE" logs job/migrate --all-containers
   ```

   Goose runs each migration in its own transaction unless the file says otherwise, so earlier ones of the same upgrade may already be applied.
3. **A pod does not become ready:** read its log and events with `logs` and `describe pod`. The API and the page keep their old pods until new ones are ready.
4. Correct the cause and run the same `helm upgrade --install` again. If a pod of a store is stuck, [free it](#free-a-store-that-cannot-start) as well.
5. Or [go back to the previous version](#go-back-to-an-older-version).

**If Helm was interrupted**, look at the status with `helm history`:

- After Ctrl-C it is `failed`. Go on as above.
- If Helm was killed or the machine lost power, it is `pending-upgrade`. Every upgrade is then refused with `another operation (install/upgrade/rollback) is in progress`. Make sure that nobody else is running Helm, then [roll back](#go-back-to-an-older-version) to the last revision that is `deployed` or `superseded`. After that, upgrades work again.

### Free a store that cannot start

This is for PostgreSQL, NATS, VictoriaMetrics and SeaweedFS. Kubernetes does not replace a StatefulSet pod that never became ready, not even after a correction. You have to delete it. The volume stays.

First give the cluster the right template, in one of two ways:

- **Go back**, without `--wait`, because Helm would wait for the stuck pod:

  ```sh
  helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" history arb-stores
  helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" rollback arb-stores REVISION
  ```

- **Or go forward:** correct the values and run the upgrade of `arb-stores` again. It waits for the stuck pod, so do the next step in a second terminal while it runs.

Then delete the pod:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" delete pod postgres-0
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" rollout status statefulset/postgres --timeout=2m
```

## Go back to an older version

`helm rollback` returns to the templates and images of an earlier revision. It **never changes the database**. Go back only if that version works with the new tables, see the [runbooks](../../docs/operations/runbooks.md#go-back-to-an-older-version).

**Always name the revision.** Without a number Helm takes the one before the current one, even if that one failed. Choose a revision with the status `superseded` or `deployed`:

```sh
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" history arb
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" rollback arb REVISION --wait --timeout 5m
```

For `arb-stores` see [Free a store that cannot start](#free-a-store-that-cannot-start). An older store may be unable to read what a newer one wrote. Read [its upgrade notes](../compose/README.md#upgrade-seaweedfs-or-victoriametrics) first.

**To undo migrations as well**, read their undo parts first: they can delete data, and there is no automatic backup (#47). Save the database now. The file holds the accounts of your users with their password hashes, so only you may read it, and it stays out of the checkout. The checks do not cover restoring it:

```sh
(umask 077 && kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec postgres-0 -- \
    pg_dump -h /var/run/postgresql -U arb -d arb -Fc > ~/before-migrate-down.dump)
```

Then choose the order:

- The older version works with the new tables: roll back `arb`, then undo the migrations. The services keep running.
- It does not: stop the services, undo the migrations, then roll back `arb`, which starts the services again. This stops them, but not Redis:

  ```sh
  kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get deployments -o name | grep -v /redis |
      xargs kubectl --context "$CONTEXT" --namespace "$NAMESPACE" scale --replicas=0
  kubectl --context "$CONTEXT" --namespace "$NAMESPACE" wait pod --for=delete --timeout=90s \
      -l 'app.kubernetes.io/name in (api,arbitrage-engine,market-data,notifier,frontend)'
  ```

A rollback runs no jobs, so the last job `migrate` and its SQL are still in the cluster. The following copies the job with another command; `VERSION` is the number of the newest migration to keep, for example `9`. **Every migration above it is undone**, and with a number that is too low that includes the accounts:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get job migrate -o json |
    jq --arg version VERSION -f deploy/helm/migrate-down.jq |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" create -f -
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" wait --for=condition=complete job/migrate-down --timeout=5m
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" logs job/migrate-down --all-containers
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" delete job migrate-down
```

If the job fails, `wait` goes on until its 5 minutes are over. Press Ctrl-C and read the log.

Undo the migrations before you run `helm upgrade` with the older chart: that replaces the SQL, and the undo part of the newer migrations is then gone from the cluster.

## Change the passwords

This changes every password of the database, the key of SeaweedFS and the keys of NATS. The password of Grafana, the address for alerts and the key of the probe stay.

**First let NATS accept the old and the new keys.** It takes new ones at a restart, and the services change one after the other. The upgrade restarts NATS and nothing else; signals pause for a few seconds:

```sh
NEW_ENV_DIR=$(deploy/compose/init-credentials.sh)   # move it to a safe place, as in step 3
deploy/helm/nats-secret.sh "$NEW_ENV_DIR" "$ARB_LOCAL_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" apply --server-side -f -
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" upgrade --install arb-stores deploy/helm/arb-stores \
    -f deploy/helm/arb-stores/values-staging.yaml -f my-stores.yaml --wait --timeout 5m
```

**Then change everything.** Prepare it completely and run the commands without a pause: from `password-sql.sh` on, services with the old password lose the database, and an engine stops calculating after 60 seconds without it.

```sh
cp "$ARB_LOCAL_ENV_DIR/grafana.env" "$NEW_ENV_DIR/"
cp "$ARB_LOCAL_ENV_DIR/probe/api-key" "$NEW_ENV_DIR/probe/"
deploy/helm/create-secrets.sh "$NEW_ENV_DIR" "$ARB_LOCAL_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" apply --server-side -f -
deploy/helm/password-sql.sh "$NEW_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec -i postgres-0 -- \
        psql -X -q -v ON_ERROR_STOP=1 -h /var/run/postgresql -U arb -d arb
```

Then run the two commands of step 5 with your current values, but **`arb` first and `arb-stores` second**, so that `market-data` can store its last segments with the old key. Between them take the old keys out of the Secret of NATS:

```sh
deploy/helm/nats-secret.sh "$NEW_ENV_DIR" |
    kubectl --context "$CONTEXT" --namespace "$NAMESPACE" apply --server-side -f -
```

The upgrade of `arb-stores` then restarts NATS, which refuses the old keys from there on. Join the three commands with `&&`: the new `market-data` already has the new key and tries for 45 seconds to store a segment. If SeaweedFS gets the new key later than that, segments are lost. The upgrade of `arb` sets the passwords of the API, the notifier and the operator, and each upgrade replaces the pods whose Secret changed. `password-sql.sh` sets the other three, which PostgreSQL otherwise reads only when it creates the database. Only the new directory is valid afterwards.

If the upgrade fails, correct the cause and repeat it. Do not go back to the old Secrets: the database already has the new passwords.

## Remove and install again

```sh
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" uninstall arb --wait
helm --kube-context "$CONTEXT" --namespace "$NAMESPACE" uninstall arb-stores --wait
```

The services go first, so that the engines can release their partitions. The volumes and the Secrets stay, and step 5 brings the system back with the same data. To delete the data, delete the volume claims by hand. Redis has no volume on purpose.

## Things to know

- **A changed Secret acts at the next `helm upgrade`,** which replaces the pods that read it. PostgreSQL itself does not restart. See [Change the passwords](#change-the-passwords). This needs `helm upgrade`: a tool that applies the output of `helm template` cannot see the Secrets, so restart those pods yourself.
- **SeaweedFS accepts writes about 15 seconds after a restart.** Its readiness check waits for that. `market-data` tries for 45 seconds to store a segment (three quarters of `ARCHIVE_SEGMENT_SECONDS`) and logs `archive upload failed; trying again`. A restart that is shorter than that costs nothing. A longer outage costs the segments that close during it, and the next one that is stored records the gap.
- **Real feeds need more memory for `market-data`.** During an outage of SeaweedFS a pod keeps up to 96 MiB for each market, and its limit is 128 MiB. The synthetic feeds need far less. See [the archive decision](../../docs/decisions/archive.md#segments-27).
- **A full disk of SeaweedFS does not make its pod unready.** It refuses writes, and reading goes on. You see it at `market-data`: warnings `archive interval incomplete`, and `failed` and `last_error` in `/v1/archive/status`. Look at the space with `kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec s3-0 -- df -h /data`.
- **Groups of files.** On storage where Kubernetes manages the group (`fsGroup`), the first start of a store sets it for all files. The test cluster has no such storage, so this is not tested.
- **`market-data` has a short gap in every update,** because two collectors for one market must never run together.
- **A new venue restarts every `market-data`.** Each one is told how many there are, so that the alert "Service down" notices a missing one. For the same reason the alert fires after `kubectl scale`.
- **Telegram is off.** The charts have no setting for a bot token. The notifier evaluates the rules and sends nothing.

## Checks

| Command | What it does |
| --- | --- |
| `make helm-check` | Renders both charts with each values file and validates the result. Needs no cluster |
| `make qa-k8s` | Creates a k3d cluster in Docker, installs the charts, checks them from outside and removes the cluster |

`make qa-k8s` never touches another cluster. It works with its own kubeconfig and refuses every context, server or option that is not its own; `qa/k8s/guard-test.sh` proves that. It checks:

1. the first installation: roles, then migrations, then all pods ready, the services without waiting for Grafana;
2. a signal in the browser through the ingress, equal to the REST answer, one stream that lives for 80 seconds, and the security headers of the page and the API;
3. the login limit counts each client by its own address, and a forged `X-Forwarded-For` does not help. The ingress does not show `/metrics` of the API;
4. every connection of the table above, and the refusal of all others. Three ports outside of the namespace accept everyone, so there only the rules for outgoing connections can refuse: a second port of the DNS pods, the API server at the address of the node, and an address that stands for the internet. The check fails when a pod of the charts is not in its table, a port of the table was not found or a test pod has no network;
5. an upgrade with a new migration under constant requests: both jobs ran, no request failed twice, the stream came back, the engines started a new epoch, and accounts, history, archive and series are the same;
6. a broken migration: Helm shows its error, no pod is replaced, and the same command works after the correction;
7. the ways back: the previous services on the newer database, the undone migrations, and PostgreSQL after an upgrade to a missing image;
8. removal and a new installation: the volumes, the data and the login of step 2 are the same;
9. every service and store stops by itself, and the engines release their partitions. Only the file server of the page is killed; it holds nothing;
10. new passwords and a new archive key under constant requests: the old ones are refused and the archive has no gap. This runs before step 8;
11. VictoriaMetrics collects the metrics of every process, the probe fails without a key and succeeds after the key was added, and Grafana has loaded every rule and dashboard and evaluates the rules on data;
12. nothing ran out of memory, the logs hold no passwords, and no cluster, container, network or volume is left. The downloaded images and `build/tools` stay.

**Copies of the images.** A run that succeeded keeps the published images, about 1 GB, in `~/.cache/arb-qa-k8s`, and the next one loads them from there instead of downloading them. Each file is named by the digest of its image, or by the tag for the images of k3s; one that cannot be loaded is downloaded again, and those of old versions are deleted. Other files in the directory stay. The run prints how many images came from there. [`K8S_IMAGE_CACHE`](../../docs/reference/configuration.md#checks-and-acceptance-runs) names another directory, and an empty value switches the copies off.

The vulnerability scan of `make qa-smoke` covers the images that the charts share with Compose. It does not cover the test tools, k3s and its Traefik, or the Traefik of your cluster.
