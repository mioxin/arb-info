# Operator guide

This page explains how to start, stop, watch and change a running system. When something is wrong, go to the [runbooks](../operations/runbooks.md).

**What exists today:** a Compose stack for one machine and [Helm charts](../../deploy/helm/README.md) for Kubernetes, both with synthetic market data. `make qa-k8s` checks installation, upgrade, rollback and removal of the charts on a test cluster. Both can have [monitoring](#monitoring) with dashboards and alerts. Not implemented yet: backup and restore (#47). [Deployment](../architecture/deployment.md) describes the parts and how they depend on each other.

## Start a local stack

You need Docker with Compose 2.17 or later, OpenSSL, and Go and Node.js as in the [developer guide](developer.md#first-run). Work in the root of the repository.

**1. Build.** The images only pack what is already built:

```sh
CGO_ENABLED=0 GOOS=linux go build -trimpath -o build/ ./cmd/...
(cd frontend && npm ci && npm run build)
```

**2. Create the credentials** and keep the path. A database that was created with one set of passwords does not accept another:

```sh
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
```

The directory is in `/tmp`, which a restart of the machine may empty. Move it to a private place outside the repository if you want to keep the data.

**3. Start the stores and prepare the database:**

```sh
docker compose up -d --wait postgres redis nats victoriametrics s3
docker compose run --rm --no-deps provision-roles
docker compose run --rm --no-deps migrate
```

**4. Start the services:**

```sh
alias arb='docker compose -f compose.yaml -f deploy/compose/apps.yaml'
arb up -d --build --wait
arb ps
```

All services are `healthy` after about 10 seconds.

**5. Create the first admin.** The images hold only the service itself, so run the tool from `build/` in a small container on the same network:

```sh
docker run --rm --network arbanalytics_default \
  --env-file "$ARB_LOCAL_ENV_DIR/api.env" \
  --volume "$PWD/build:/tools:ro" alpine:3.25.0 \
  /tools/accessctl invite -role admin -grants api,bot,channel -ttl 1h
```

The last line of the output, `arbi_…`, is the invitation. It is shown once. `arbanalytics_default` is the network of the default project name.

Run `partitionctl` the same way, but with its own login in `operator.env`. No login of a service can move a partition:

```sh
docker run --rm --network arbanalytics_default \
  --env-file "$ARB_LOCAL_ENV_DIR/operator.env" \
  --volume "$PWD/build:/tools:ro" alpine:3.25.0 \
  /tools/partitionctl list
```

**6. Register and log in.** Use Bash, `curl` and `jq`. Docker chooses a free port for the API, so ask for it first. Enter the invitation from step 5 and a new password of at least 12 characters:

```sh
ARB_BASE_URL="http://$(arb port api 8080)"
read -rp 'Invitation: ' ARB_INVITATION
read -rsp 'New password: ' ARB_PASSWORD; echo
export ARB_BASE_URL ARB_INVITATION ARB_PASSWORD

jq -n '{invitation: env.ARB_INVITATION, username: "first.admin", password: env.ARB_PASSWORD}' |
  curl --fail-with-body -sS -H 'Content-Type: application/json' --data @- \
    "$ARB_BASE_URL/v1/auth/register"

ARB_COOKIE=$(jq -n '{username: "first.admin", password: env.ARB_PASSWORD}' |
  curl -fsS -D - -o /dev/null -H 'Content-Type: application/json' --data @- \
    "$ARB_BASE_URL/v1/auth/login" |
  sed -n 's/^[Ss]et-[Cc]ookie: \([^;]*\).*/\1/p')
```

The registration answers with a `user_id`. The session cookie is marked for HTTPS only, and this local address has no HTTPS. Therefore the commands read the cookie from the answer and send it as a header. Do this on your own machine only.

**7. Create an API key and see signals:**

```sh
ARB_API_KEY=$(curl -fsS -H "Cookie: $ARB_COOKIE" -H 'Content-Type: application/json' \
  --data '{"name": "local", "scopes": ["read", "settings"]}' \
  "$ARB_BASE_URL/v1/keys" | jq -r .secret)
export ARB_API_KEY
docs/api/examples/rest.sh
```

The script prints the presets, the current signals and the latest changes. The synthetic prices move, so `signals=0` can happen; run it again after a few seconds. [Integrating with the API](../api/README.md) continues from here.

**8. Open the web page, if you need it.** The web page and the API are two containers on two ports, but the page expects both on one HTTPS address. Put a proxy in front that sends `/v1` to `api` and everything else to `frontend`. [qa/channels/traefik.yml](../../qa/channels/traefik.yml) is a working example for tests, with the ports of its own test run. This step has not been tried with the stack of this page.

**Stop:** `arb down` keeps the data. `arb down --volumes` deletes it. Then delete the credentials directory too. A new start on kept data needs the same credentials. It has not been tried with the whole stack; the smoke test only replaces the PostgreSQL container on its volume.

[deploy/compose/README.md](../../deploy/compose/README.md) describes each container. The notifier of this stack has no bot token and therefore sends nothing, see [Telegram](#connect-telegram).

## Order of start and stop

```mermaid
flowchart LR
  pg[(PostgreSQL)] -->|then| roles[Roles]
  roles -->|then| mig[Migrations]
  mig -->|then| eng[arbitrage-engine]
  nats[(NATS)] -->|must answer before| md[market-data]
  nats -->|must answer before| eng
  redis[(Redis)] -->|needed to be ready| eng
  eng -->|creates the projection for| api[api]
  mig -->|then| not[notifier]
  nats -->|must answer before| not
```

- At start, `market-data`, the engine and the notifier wait up to 10 seconds for each connection to NATS and log `NATS not reachable yet`. The engine has two connections. Then they end with an error. The engine also needs PostgreSQL and does not wait for it. Let the platform restart them.
- The API starts without its stores and becomes ready when an engine has filled Redis.
- After the start, every service survives the loss of a store and recovers by itself.
- To stop, send SIGTERM and wait until the process has ended. The Compose files allow 7 seconds, but [no fixed time is guaranteed](../reference/limits.md#processes). An engine that ends by itself releases its work, and the next one can start at once. After a kill, the consumer role waits until the old process has been silent for about 70 seconds.

## Configuration and secrets

- [Configuration](../reference/configuration.md) lists every variable, [Files](../reference/files.md) the topology, feeds and partitions files.
- Settings are read at start only. Change a value, then restart the service.
- The topology file belongs to the engines **and** the API. Change it for both at the same time.
- Secrets are the database logins, the S3 credentials and the bot token. Supply them as files or from a secret store. The bot token is accepted only as a file.

| Database role | Used by | May |
| --- | --- | --- |
| `arb` | Role step only | Everything. Never give it to a service |
| `arb_migrate` | Migrations | Create and change tables |
| `arb_app` | Engine | Write the signal history and serve partitions. No access to accounts |
| `arb_api` | API, `accessctl` | Manage accounts, access and alert rules, read the signal history |
| `arb_notifier` | Notifier | Its own tables and what it reads for alerts |
| `arb_operator` | `partitionctl` | Move partitions. Keep this login away from every service |

[Database owners and rights](../../db/privileges.md) lists every right. The services connect to PostgreSQL directly, without a pooler, see [ADR 63](../adr/0063-direct-postgresql-with-roles.md).

**Network.** Only the web page and `/v1` of the API may be public. The other services answer without a login and must stay internal, see [Ports](../reference/limits.md#ports). The proxy must also:

- serve HTTPS, because the session cookie is sent over HTTPS only;
- pass WebSocket connections on;
- set `X-Forwarded-For`, and its network must be in `API_TRUSTED_PROXIES`. Otherwise all users share one login limit;
- send these headers with every answer. [web.md](../decisions/web.md#production-ingress-stage-11) gives the reasons, and [qa/channels/traefik.yml](../../qa/channels/traefik.yml) has them for Traefik:

  | Header | Value |
  | --- | --- |
  | `Content-Security-Policy` | `default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'` |
  | `X-Content-Type-Options` | `nosniff` |
  | `Referrer-Policy` | `same-origin` |
  | `Strict-Transport-Security` | `max-age=2592000`, only when the host will keep a valid certificate |

**Clocks.** Synchronize the clock of every machine, for example with `chrony`. Signals expire by it, and [0.5 seconds of difference](../architecture/quality.md#freshness) are allowed.

## Is it healthy

| Question | Where |
| --- | --- |
| Is the process alive? | `/health` answers 200 |
| Can it work? | `/ready` answers 200, otherwise 503. The answer has no text, so look at the log for the reason |
| Who calculates what? | `/v1/partitions` of the engine, or `partitionctl list` |
| Are history and signals up to date? | Log line `consumers` of the engine every 30 s: `history_pending` and `projection_pending` near 0. `consumer backlog` is a warning |
| Were signals lost? | Log line `engine runtime` every 30 s: `dropped` and `failed` do not grow |
| Does the engine keep up? | The same line: `merged_books` and `late_books` grow slowly or not at all. Fast growth means [too much input](../operations/runbooks.md#the-engine-does-not-keep-up) |
| Is the archive written? | `/v1/archive/status` of `market-data`: `written` grows, `failed` and `dropped` do not |
| Are alerts sent? | `/status` of the notifier: `role` `leader` on exactly one, `sender_state` `running`, `consumer_pending` near 0, `oldest_due_age_ms` small |
| Are books complete? | Series `arb_l2_ready` in VictoriaMetrics: 1 for each market |
| What do the numbers say? | `/metrics` of each service. [What to watch](../reference/metrics.md#what-to-watch) lists the useful expressions |

A service in Compose shows its ready state in `arb ps`. From inside a container, `/service ready` asks the same.

**Do not restart a service only because it is not ready.** It reconnects by itself, and a restart helps only when the process has ended or hangs. Use `/health` for restarts and `/ready` for traffic.

The services write logs to standard error. With the monitoring below you need not ask these questions by hand.

## Monitoring

VictoriaMetrics collects the metrics of all services, a probe asks the API for the current signals every 30 seconds, and Grafana shows dashboards and sends alerts. In Compose it is a third file for a stack that [runs already](#start-a-local-stack), and this section starts it. The Helm charts install it with the rest: follow [their guide](../../deploy/helm/README.md#monitoring), and read "What to know" below.

**1. Say where alerts go.** Grafana sends them as JSON with `POST` to one address. Write it into `grafana.env` in your credentials directory, in place of the one that leads nowhere:

```
ALERT_WEBHOOK_URL=https://…
```

Without this step, alerts are only visible in Grafana. The address may contain a token, so treat it as a secret.

**2. Give the probe a key.** Create one for it alone, with the scope `read`, by an account that stays. This uses the variables of [steps 6 and 7](#start-a-local-stack):

```sh
curl -fsS -H "Cookie: $ARB_COOKIE" -H 'Content-Type: application/json' \
  --data '{"name": "probe", "scopes": ["read"]}' \
  "$ARB_BASE_URL/v1/keys" | jq -j .secret > "$ARB_LOCAL_ENV_DIR/probe/api-key"
```

Until then the alert "API probe failed" is right to fire. A new key works without a restart.

**3. Start it:**

```sh
alias arb='docker compose -f compose.yaml -f deploy/compose/apps.yaml -f deploy/compose/monitoring.yaml'
arb up -d --wait
echo "http://$(arb port grafana 3000)"
```

Open the address on the same machine and log in as `admin`. The password is in `grafana.env`. From another machine use an SSH tunnel. Never publish this port.

A credentials directory from an older version has no `grafana.env` and no key file. Add them once:

```sh
(umask 077 && printf 'GF_SECURITY_ADMIN_PASSWORD=%s\nALERT_WEBHOOK_URL=http://alert-receiver.invalid/\n' \
  "$(openssl rand -hex 32)" > "$ARB_LOCAL_ENV_DIR/grafana.env")
mkdir -m 0755 "$ARB_LOCAL_ENV_DIR/probe"
install -m 0644 /dev/null "$ARB_LOCAL_ENV_DIR/probe/api-key"
```

**What to know:**

- Each alert has an entry in the [runbooks](../operations/runbooks.md#alerts). A message about an open alert is repeated every 4 hours, and another one says that it is over.
- Dashboards and rules are files in `deploy/monitoring/`. Change them there and restart Grafana; the pages cannot be saved. After `arb restart grafana`, silences are gone and open alerts are sent again. A change in `grafana.env` needs `arb up -d grafana` instead. On Kubernetes both need `helm upgrade`.
- A message comes 3 to 5 minutes after the fault: most alerts wait for 2 minutes, and collecting, checking and sending take 1 to 3 more. Alerts that wait longer, such as "API errors" with 10 minutes, come later.
- **If you run several processes of a service in Compose, say how many.** Set [`EXPECTED_PROCESSES`](../reference/configuration.md#every-service) to that number for each of them. The default is 1, and then "Service down" stays silent when one of two is gone. A process that is still there but stuck is noticed in any case. The Helm charts set the number.
- **On Kubernetes, a release that is `failed` can still run.** Helm waits for Grafana and the probe too. If only they do not start, the services work; [what to do then](../../deploy/helm/README.md#monitoring).
- **Nothing watches Grafana.** If it stops, no alert comes. Look at it from time to time, or let another system ask its `/api/health`.

## More than one process

| Service | How many | Rule |
| --- | --- | --- |
| `api` | Any number | `EXPECTED_PROCESSES`. Limits count for each process, also the one of 200 streams |
| `notifier` | Two for quick replacement | `EXPECTED_PROCESSES`. One leads, the others wait |
| `arbitrage-engine` | One for each group of assets | [Partitions file](../reference/files.md#partitions-file) and a different `ENGINE_INSTANCE` for each. There is no automatic takeover |
| `market-data` | One for each group of markets | A market belongs into one feeds file only |

[`EXPECTED_PROCESSES`](../reference/configuration.md#every-service) is only for the alert "Service down". Give every process of a service, also engines and `market-data`, the number that you run. Without it the alert does not notice when one of several is gone.

Never start two engines with the same `ENGINE_INSTANCE` for long. The newer takes the work from the older, which is what happens during a rolling update.

## Move an asset to another engine

Use this before maintenance or to spread load. The target must be running with the same topology.

1. `partitionctl list` shows the partition, its owner and its name, for example `synthetic_BTC`.
2. `partitionctl handover synthetic_BTC engine-a engine-b`
3. Check with `partitionctl list`: the new owner, a session instead of `-`, and a higher epoch.
4. Change the partitions file to match.

Open signals of this asset are withdrawn and open again at the new engine. For the row `__consumers__` the new engine first waits until the old one has stopped.

## Connect Telegram

1. Create a bot with BotFather. Save its token, and nothing else, in a file that only the notifier can read.
2. Give the notifier `TELEGRAM_BOT_TOKEN_FILE` and `WEB_BASE_URL`, and the API `TELEGRAM_BOT_USERNAME` of the same bot. Restart both. With another bot's name, users would send their link tokens to that other bot.
3. `/status` of the notifier shows `sender_state` `running`.
4. For the shared channel create a **new private** channel and make the bot its administrator with the rights to post, to invite and to ban. Enter its chat ID on the page Admin, Channel. The bot cannot see members who joined earlier, so do not reuse an old channel.

The bot must not be used by another program at the same time, because Telegram hands each update to one reader only.

## Update to a new version

1. Read the pull requests for migrations and changes of the configuration files.
2. If the image of SeaweedFS or VictoriaMetrics changes, back up their volumes and replace them now: [the steps](../../deploy/compose/README.md#upgrade-seaweedfs-or-victoriametrics). Do not leave this for later, because starting `market-data` also starts the new stores.
3. **An update to the first version with users in NATS** needs keys: [the steps](../../deploy/compose/README.md#upgrade-to-one-nats-user-per-service).
4. Run `docker compose run --rm migrate`. It also prepares the roles. **An update across migration 00009** needs more: two new logins before it, the API and the notifier stopped, and a new password for `arb_app` after it. Follow [the steps](../../deploy/compose/README.md#upgrade-to-one-role-per-service-migration-00009) instead of this list.
5. Restart NATS with the rights of the new version: `arb up -d --force-recreate --wait nats`. A plain `up` does not notice them, and NATS would refuse what is new. Signals pause for a few seconds.
6. Replace **all engines together**. History and projection run inside one of the engines and must understand the events of all others.
7. Replace the API and the notifier, then `market-data`. Files with new fields must arrive together with the programs that know them.
8. Check the table [above](#is-it-healthy).

Going back needs more care, because data may already have the new form. Steps exist for five borders: [before the users of NATS](../../deploy/compose/README.md#upgrade-to-one-nats-user-per-service), [before SeaweedFS 4.59 and VictoriaMetrics v1.159.0](../../deploy/compose/README.md#upgrade-seaweedfs-or-victoriametrics), [before one role per service](../../deploy/compose/README.md#upgrade-to-one-role-per-service-migration-00009), [before stage 8](../decisions/partitions.md#rollback-to-a-release-before-stage-8) and [before the notifier](../decisions/notifier.md#rollback). The first one comes before you start anything of an older release, whichever of the others you need.

## Data that must be kept

| Store | If it is lost |
| --- | --- |
| PostgreSQL | Accounts, keys, rules, history and ownership are gone. **There is no backup yet** (planned, #47) |
| Archive in S3 | Replay of the last 24 hours is impossible. New data is stored at once |
| VictoriaMetrics | Charts lose their past |
| NATS | Signals that the consumers had not read yet are missing in history |
| Redis | Nothing. The engines fill it again |
