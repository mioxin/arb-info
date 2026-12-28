# Helm charts

Two charts install the system on Kubernetes, in one namespace:

| Chart | Contents | Install |
| --- | --- | --- |
| `arb-stores` | PostgreSQL, Redis, NATS, VictoriaMetrics, SeaweedFS and the rule that closes the namespace | First |
| `arb` | The four services, the web page, the ingress, and the jobs that create database roles and tables | Second |

`make qa-k8s` installs both on a throwaway cluster and checks them, see [Checks](#checks). There is no backup yet (#47), and only synthetic market data.

## What the cluster needs

- Kubernetes 1.34 or later. The checks run on 1.36.
- **A network plugin that enforces NetworkPolicy.** Without one the policies are accepted and do nothing: every pod of the cluster can then read and delete the archive in SeaweedFS and connect to NATS and Redis without a password.
- Traefik 3 as ingress controller, with an entry point `websecure` for HTTPS. The charts use its resource `Middleware` for the `Content-Security-Policy` of the page.
- Traefik must see the address of the client. If its Service is reached through the nodes, set `externalTrafficPolicy: Local`. Otherwise all users share one login limit.
- A storage class for volumes that one node mounts (`ReadWriteOnce`).
- Memory: the pods request 1.8 GiB and may use up to 4.2 GiB, with two engines and three venues.
- Images that the nodes can download without a login. The charts have no setting for a registry password.

On your machine: Helm 4, `kubectl`, `jq` and OpenSSL; for the images also Docker, and Go, Node.js and npm in the versions of [the build guide](../../docs/build.md).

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

**3. Secrets.** Create the passwords once. The database accepts only the passwords it was created with:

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
| `arb-engine`, `arb-api`, `arb-notifier` | The service of that name |
| `arb-s3` | SeaweedFS and `market-data` |
| The TLS certificate | Traefik |

**Keep the directory.** It lies in `/tmp`, where a restart of your machine can delete the only copy. Move it to a safe place and set `ARB_LOCAL_ENV_DIR` to the new path; step 6 needs it.

`create-secrets.sh` only prints. No service gets the login of the operator. **Restrict who may read the Secret `arb-postgres`:** it holds the passwords of the operator and of the superuser, because the job `provision-roles` needs them.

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

## Values

The schema of each chart refuses unknown names and missing values.

| `arb-stores` | Default | Meaning |
| --- | --- | --- |
| `images.nats` | Required | Your NATS image |
| `images.postgres`, `redis`, `victoriametrics`, `s3` | As in `compose.yaml` | Published images |
| `storage.className` | Required | Storage class of all volumes |
| `storage.postgres`, `nats`, `victoriametrics`, `s3` | 20, 5, 5 and 10 `Gi` | Size of each volume. Kubernetes does not let an upgrade change it |

| `arb` | Default | Meaning |
| --- | --- | --- |
| `images.api`, `engine`, `marketData`, `notifier`, `frontend` | Required | Your images |
| `images.provisionRoles`, `migrate` | As in `compose.yaml` | PostgreSQL client and Goose |
| `engines` | `engine-a`, `engine-b` | One engine for each name. The partitions file uses the same names |
| `ingress.host` | Required | Host name of the page and the API |
| `ingress.tlsSecret` | Required | Secret with the certificate |
| `ingress.className` | `traefik` | Ingress class |
| `ingress.controller.namespace`, `podLabels` | `kube-system`, `app.kubernetes.io/name: traefik` | The only pods that may connect to the API and the page |
| `ingress.podNetwork` | Required | Network of the pods (CIDR). The API believes `X-Forwarded-For` from it |
| `topology`, `partitions` | Required | JSON files, with `--set-file` |
| `feeds.<venue>` | At least one | JSON file. Each venue gets its own `market-data` |

## Who may connect

Everything that is not in this table is refused, also from other namespaces. `make qa-k8s` tries every pair inside the namespace, and every port from one pod in another namespace.

| Port | Allowed from |
| --- | --- |
| PostgreSQL 5432 | engine, API, notifier, `provision-roles`, `migrate` |
| Redis 6379 | engine, API |
| NATS 4222 | engine, `market-data`, notifier |
| NATS 8222 (state) | engine, `market-data`, notifier, API |
| VictoriaMetrics 8428 | `market-data` |
| SeaweedFS 8333 (S3) | `market-data` |
| API and page 8080 | Traefik |

The nodes can always connect, because Kubernetes checks the pods from there. With many network plugins a pod with `hostNetwork` counts as its node, so it can reach SeaweedFS too. The policies do not limit outgoing connections.

**Check once that your cluster enforces the policies.** This asks a port of SeaweedFS that nobody may reach, from a pod in the namespace `default`:

```sh
kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec s3-0 -- \
    curl -s -m 5 -o /dev/null http://127.0.0.1:9333/ && echo 'SeaweedFS answers'
S3_IP=$(kubectl --context "$CONTEXT" --namespace "$NAMESPACE" get pod s3-0 -o jsonpath='{.status.podIP}')
kubectl --context "$CONTEXT" --namespace default run policy-check --rm -i --restart=Never \
    --image=curlimages/curl:8.17.0 --command -- sh -c "
        curl -sk -m 5 -o /dev/null https://kubernetes.default && echo 'the network works'
        curl -s -m 5 -o /dev/null http://$S3_IP:9333/
        case \$? in 0) echo 'THE PORT IS OPEN' ;; 7|28) echo 'the port is closed' ;; *) echo 'NOT CHECKED' ;; esac"
```

The answer must be three lines: `SeaweedFS answers`, `the network works` and `the port is closed`. Any other answer means that the rule was not shown to work.

## When an installation or upgrade fails

Helm marks the release as `failed` and changes nothing back. The steps below follow from how Helm works. The checks cover only the first installation so far; upgrade and rollback are still open (#88).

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
4. Correct the cause and run the same `helm upgrade --install` again.
5. `helm rollback arb` returns to the previous templates and images. It **never changes the database**. Go back only if the previous version works with the new tables, see the [runbooks](../../docs/operations/runbooks.md).

## Things to know

- **Data survives `helm uninstall`.** The volumes and the Secrets stay. Whoever wants to delete the data deletes the volume claims by hand. Redis has no volume on purpose.
- **Changed Secrets restart nothing.** Apply them, then restart the deployments that read them. The passwords of the API, the notifier and the operator change in the database when `provision-roles` runs, that is with the next `helm upgrade`. The others were set when the database was created; change them in PostgreSQL as well.
- **SeaweedFS accepts writes about 15 seconds after a restart.** Its readiness check waits for that. `market-data` tries for 45 seconds to store a segment (three quarters of `ARCHIVE_SEGMENT_SECONDS`) and logs `archive upload failed; trying again`. A restart that is shorter than that costs nothing. A longer outage costs the segments that close during it, and the next one that is stored records the gap.
- **Real feeds need more memory for `market-data`.** During an outage of SeaweedFS a pod keeps up to 96 MiB for each market, and its limit is 128 MiB. The synthetic feeds need far less. See [the archive decision](../../docs/decisions/archive.md#segments-27).
- **A full disk of SeaweedFS does not make its pod unready.** It refuses writes, and reading goes on. You see it at `market-data`: warnings `archive interval incomplete`, and `failed` and `last_error` in `/v1/archive/status`. Look at the space with `kubectl --context "$CONTEXT" --namespace "$NAMESPACE" exec s3-0 -- df -h /data`.
- **Groups of files.** On storage where Kubernetes manages the group (`fsGroup`), the first start of a store sets it for all files. The test cluster has no such storage, so this is not tested.
- **`market-data` has a short gap in every update,** because two collectors for one market must never run together.
- **Telegram is off.** The charts have no setting for a bot token. The notifier evaluates the rules and sends nothing.

## Checks

| Command | What it does |
| --- | --- |
| `make helm-check` | Renders both charts with each values file and validates the result. Needs no cluster |
| `make qa-k8s` | Creates a k3d cluster in Docker, installs the charts, checks them from outside and removes the cluster |

`make qa-k8s` never touches another cluster. It works with its own kubeconfig and refuses every context, server or option that is not its own; `qa/k8s/guard-test.sh` proves that. It checks:

1. the first installation: roles, then migrations, then all pods ready;
2. a signal in the browser through the ingress, equal to the REST answer, and one stream that lives for 80 seconds;
3. the login limit counts each client by its own address, and a forged `X-Forwarded-For` does not help;
4. every connection of the table above, and the refusal of all others. The check fails when a port of the table was not found or a test pod has no network;
5. every service and store stops by itself, and the engines release their partitions. Only the file server of the page is killed; it holds nothing;
6. nothing ran out of memory, the logs hold no passwords, and no cluster, container, network or volume is left. The downloaded images and `build/tools` stay.

The vulnerability scan of `make qa-smoke` covers the images that the charts share with Compose. It does not cover the test tools, k3s and its Traefik, or the Traefik of your cluster.
