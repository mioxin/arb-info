# Configuration

Every program reads its settings from environment variables. The four services take no flags. The [command-line tools](command-line.md) take flags as well. The three JSON files that some variables point to are described in [Files](files.md), fixed limits in [Limits](limits.md).

How to read the tables:

- **Required** means that the program does not start without the variable.
- An empty variable counts as unset.
- "Start error" means that the program logs `service failed` with the quoted error and exits with status 1. Tools print the error to standard error and exit with 1.
- A duration is written as in Go: `250ms`, `12s`, `1h30m`. A plain number such as `5` is refused.
- Settings are read once at start. A change needs a restart.
- **Secret** marks a value that must come from a secret store or a private file, and must not appear in a command line, an image, a log or the repository.

## Every service

`market-data`, `arbitrage-engine`, `api` and `notifier` share one host for HTTP, readiness and shutdown.

| Variable | Type and default | Effect | When it is wrong |
| --- | --- | --- | --- |
| `HTTP_ADDR` | `host:port`, default `:8080` | Listen address. `service health` and `service ready` also call this address | Start error `listen: …` |
| `READINESS_URLS` | Comma-separated absolute HTTP(S) URLs, default empty | `/ready` answers 200 only while each URL answers 2xx. Redirects are not followed | Start error `READINESS_URLS entry N must be an absolute HTTP(S) URL` |
| `POSTGRES_DSN` | PostgreSQL URL or DSN, **secret** | Adds a PostgreSQL probe to `/ready`. The engine, the API and the notifier also need it for their work | Start error `invalid POSTGRES_DSN` |
| `REDIS_URL` | `redis://` or `rediss://` URL, **secret** when it holds a password | Adds a Redis probe to `/ready`. The engine and the API also need it for their work | Start error `invalid REDIS_URL` |
| `S3_BUCKET`, `S3_ENDPOINT` | Bucket name and one absolute HTTP(S) URL, default empty | Adds a signed bucket request to `/ready`. Not needed for the archive, which has [its own variables](#market-data) | Start error `S3_BUCKET and S3_ENDPOINT must be set together`, or `S3_ENDPOINT must be one absolute HTTP(S) URL` |
| `AWS_REGION` | Text, default empty | Region of the S3 requests. Required with `S3_BUCKET` and with `MARKET_FEEDS` | Start error `AWS_REGION is required for S3 readiness` |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | Text, **secret** | S3 credentials | Not checked at start. Requests fail later: `/ready` answers 503 for the probe, the archive counts failed segments |
| `EXPECTED_PROCESSES` | Whole number from 1, default 1 | How many processes of this service you run. It changes nothing in the service: the alert "Service down" fires when fewer answer, and also when one that is there does not. The Helm charts set it | Start error `EXPECTED_PROCESSES must be a whole number from 1 to 65535`. A number that is too low hides a process that is gone |
| `PPROF_ADDR` | Loopback IP address with a port, such as `127.0.0.1:6060`, default empty | Serves [Go profiles](metrics.md#profiles) at this address. Unset: off. For a diagnosis only | Start error `PPROF_ADDR must be a loopback IP address with a port, …`, also for a host name such as `localhost` |
| `SSL_CERT_FILE` | Path to a PEM bundle | Root certificates for HTTPS. The service images hold none, see [Build](../build.md) | HTTPS requests fail the certificate check |

The AWS SDK reads the credentials and accepts all its usual sources, for example `AWS_SESSION_TOKEN`. The PostgreSQL driver fills parts that a DSN leaves out from the `PG…` variables of PostgreSQL. Write complete DSNs, so that nothing in the environment changes them. The Helm charts set one such variable on purpose: `PGCONNECT_TIMEOUT=3` limits an attempt to connect to 3 seconds, so that a service notices early that PostgreSQL is back.

Only `market-data` starts with none of these variables. The other services have required ones.

## market-data

| Variable | Type and default | Required | Effect | When it is wrong |
| --- | --- | --- | --- | --- |
| `MARKET_FEEDS` | Path to a [feeds file](files.md#feeds-file) | No | Markets to collect. Unset: the service collects nothing and only answers health checks | Start error with the path and the reason |
| `NATS_URL` | `nats://` URL | With `MARKET_FEEDS` | Where book states are published | Unset: `marketdata: NATS_URL is required with MARKET_FEEDS`. Not reachable at start: `marketdata: connect NATS: …`. After the start it reconnects for ever |
| `NATS_NKEY_SEED` | Key that starts with `SU`, **secret** | With `MARKET_FEEDS` | Login as the NATS user `market-data`, see [its rights](../architecture/data.md#who-may-do-what-in-nats) | Unset or no key: `marketdata: connect NATS: NATS_NKEY_SEED: …`. Unknown to NATS: `nats: Authorization Violation` at start. Later the service tries again for ever and logs `NATS refuses this service` |
| `ARCHIVE_S3_ENDPOINT` | URL | With `MARKET_FEEDS` | S3 service of the order-book archive | Unset: `archive: S3 endpoint, region and bucket are required`. Not reachable: the service runs and counts failed segments |
| `ARCHIVE_S3_BUCKET` | Text | With `MARKET_FEEDS` | Archive bucket. It must exist | As above |
| `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | See [above](#every-service) | Region: with `MARKET_FEEDS` | Region and credentials of the archive | As above |
| `METRICS_URL` | Base URL of VictoriaMetrics, default empty | No | Where market series are pushed every second. Unset: no push. The [metrics](metrics.md) of the service do not depend on it | Not checked at start. Each failed push logs `metric push failed` and drops its samples |
| `ARCHIVE_SEGMENT_SECONDS` | Positive integer, default `60` | No | Length of one archive segment | `invalid ARCHIVE_SEGMENT_SECONDS` |
| `BOOK_REANNOUNCE` | Duration, default `1s`; `0` switches it off, otherwise at least `250ms` | No | How often an unchanged book is published again, so that an engine that has just started gets it | `invalid BOOK_REANNOUNCE: want 0 or a duration of at least 250ms` |
| `SYNTHETIC_CONTROL_DIR` | Directory | No, tests only | The synthetic feed writes its true book there | Start error when the file cannot be opened |

## arbitrage-engine

| Variable | Type and default | Required | Effect | When it is wrong |
| --- | --- | --- | --- | --- |
| `TOPOLOGY_FILE` | Path to a [topology file](files.md#topology-file) | Yes | Assets, markets, fees, sizes and age limits | Start error `topology: …` |
| `NATS_URL` | `nats://` URL | Yes | Source of book states, target of signals | Unset: `lifecycle: NATS, PostgreSQL and Redis URLs are required`. Not reachable at start: `lifecycle: connect publisher: …` |
| `NATS_NKEY_SEED` | Key that starts with `SU`, **secret** | Yes | Login as the NATS user `engine`, see [its rights](../architecture/data.md#who-may-do-what-in-nats) | Unset: `lifecycle: NATS_NKEY_SEED is required`. Unknown to NATS: `nats: Authorization Violation` at start. Later the service tries again for ever and logs `NATS refuses this service` |
| `POSTGRES_DSN` | DSN, role `arb_app`, **secret** | Yes | Ownership and history | Unset: as for `NATS_URL`. Not reachable at start: start error |
| `REDIS_URL` | Redis URL | Yes | Current signals | Unset: as for `NATS_URL`. Not reachable: the engine waits and retries. A Redis that stores or evicts data ends the process, see [Runbooks](../operations/runbooks.md#redis-stores-or-evicts-data) |
| `PARTITIONS_FILE` | Path to a [partitions file](files.md#partitions-file) | No | Which engine calculates which asset. Unset: this engine owns everything | Start error `partitions …`, also when it does not cover exactly the assets of the topology |
| `ENGINE_INSTANCE` | Name, default `engine` | With `PARTITIONS_FILE` | Name of this engine in the partitions file and the database | `ENGINE_INSTANCE is required with PARTITIONS_FILE`. A name that no row carries: the engine runs without work |
| `OWNERSHIP_GRACE` | Positive duration, default `60s` | No | How long an engine continues without reaching the ownership table. Then it stops calculating | `invalid OWNERSHIP_GRACE` |
| `CONSUMER_ACK_WAIT` | Positive duration, default `30s` | No | After this time NATS delivers an unconfirmed message again. One attempt may take a third of it | `invalid CONSUMER_ACK_WAIT` |
| `QA_ABANDON_ONCE` | `history` or `projection` | No, tests only | That consumer stops once without confirming a message | `lifecycle: unknown consumer … to abandon` |
| `QA_DELAY_PARTITION` | `<partition>:<duration>` | No, tests only | Publishes the signals of one partition late | `want <partition>:<positive duration>`, or `delay partition … is not in the topology` |

Give every engine the same `OWNERSHIP_GRACE` and `CONSUMER_ACK_WAIT`: an engine that takes over the consumers uses its own values to decide when a silent predecessor has stopped. An active `QA_…` variable logs a warning that starts with `QA hook active`. Never set one outside tests.

## api

| Variable | Type and default | Required | Effect | When it is wrong |
| --- | --- | --- | --- | --- |
| `TOPOLOGY_FILE` | Path to the [topology file](files.md#topology-file) of the engines | Yes | Presets, markets and sizes that clients may use | Start error `topology: …` |
| `REDIS_URL` | Redis URL | Yes | Current signals | Unset: `lifecycle: invalid Redis URL`. Not reachable: the API runs and is not ready |
| `POSTGRES_DSN` | DSN, role `arb_api`, **secret** | Yes | Accounts, keys, rules, history | Unset: `lifecycle: invalid PostgreSQL DSN`. Not reachable: the API runs and is not ready |
| `API_TRUSTED_PROXIES` | Comma-separated networks in CIDR form, default empty | Behind a proxy | Proxies whose `X-Forwarded-For` header is believed. It decides which client a login limit counts. Unset: the address of the connection counts, so all users behind one proxy share one limit | `lifecycle: invalid trusted proxy list`. A single address needs its length, for example `/32` |
| `API_RATE_AUTH_PER_MINUTE` | Positive integer, default `5` | No | Registrations and logins per client and minute, on each API process | `API_RATE_AUTH_PER_MINUTE must be a positive integer` |
| `TELEGRAM_BOT_USERNAME` | Public name of the bot without `@`, default empty | For Telegram | The bot that account links open. It must be the bot whose token the notifier holds: the API cannot check this. Unset: `POST /v1/telegram/binding` answers 503 | `notifyapi: TELEGRAM_BOT_USERNAME must be the bot's username without @` |
| `API_INSECURE_COOKIES` | `1` or unset | No, tests only | Session cookies also work over plain HTTP, under the name `arb_session` | Another value than `1` counts as unset |

`API_INSECURE_COOKIES` is only for a browser test on the local machine. With it a session cookie can travel unencrypted.

## notifier

| Variable | Type and default | Required | Effect | When it is wrong |
| --- | --- | --- | --- | --- |
| `POSTGRES_DSN` | DSN, role `arb_notifier`, **secret** | Yes | Rules, deliveries, leader lock | `notify: POSTGRES_DSN, NATS_URL and NATS_NKEY_SEED are required` |
| `NATS_URL` | `nats://` URL | Yes | Source of signals | As above. Not reachable at start: `notify: connect NATS: …` |
| `NATS_NKEY_SEED` | Key that starts with `SU`, **secret** | Yes | Login as the NATS user `notifier`, see [its rights](../architecture/data.md#who-may-do-what-in-nats) | Unset: as above. Unknown to NATS: `nats: Authorization Violation` at start. Later the service tries again for ever and logs `NATS refuses this service` |
| `TELEGRAM_BOT_TOKEN_FILE` | Path to a file with the bot token and nothing else, **secret** | To send | Switches sending on. The file is read once at start. Unset: rules are evaluated, nothing is sent | `telegram: read the bot token file: …`, or `telegram: the bot token file does not hold a bot token` |
| `TELEGRAM_BOT_TOKEN` | Not accepted | — | Protects against a token in the environment, which other programs can read | `notify: TELEGRAM_BOT_TOKEN is not accepted; …` |
| `WEB_BASE_URL` | http(s) URL without credentials, query or fragment | With a token | Address of the web page, for the link in each alert | `notify: WEB_BASE_URL must be an absolute http(s) URL …` |
| `SENDER_WORKERS` | Integer from 4 to 8, default `6` | No | Parallel sends | Not a number: `notify: invalid SENDER_WORKERS`. Outside the range: `notify: SENDER_WORKERS must be between 4 and 8`, checked only with a token |
| `CONSUMER_ACK_WAIT` | Duration, at most `15s`, default `12s` | No | As for the engine. A third of it must fit into the 5 s that the database allows one statement of this role | `notify: CONSUMER_ACK_WAIT …: a third of it must not exceed 5s, …` |
| `TELEGRAM_API_URL` | Origin, default `https://api.telegram.org` | No, tests only | Another Bot API. Each request path contains the token, so only a loopback IP address is accepted | `telegram: TELEGRAM_API_URL override needs …`, or `… must be a loopback IP address` |
| `TELEGRAM_ALLOW_INSECURE_API_URL` | `1` or unset | With the override above | Confirms the override | Another value than `1` counts as unset |

## Operator tools

| Variable | Read by | Meaning |
| --- | --- | --- |
| `POSTGRES_DSN` | `accessctl`, `partitionctl` | DSN, **secret**. `accessctl` uses the role `arb_api`, `partitionctl` the role `arb_operator`. Required: `POSTGRES_DSN is missing or invalid` |
| `ARCHIVE_S3_ENDPOINT`, `ARCHIVE_S3_BUCKET`, `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | `l2-replay` | The archive, as for [market-data](#market-data) |
| `ARB_API_KEY` | API examples `rest.sh` and `wsclient` | API key of a user, **secret**. Required |
| `ARB_BASE_URL` | `rest.sh` | Address of the API, default `http://127.0.0.1:8080` |
| `ARB_SETTINGS_PRESET`, `ARB_SETTINGS_SIZE` | `rest.sh` | When both are set, the script saves this view. The key needs the scope `settings` |

## Local Compose stack

| Variable | Meaning |
| --- | --- |
| `ARB_LOCAL_ENV_DIR` | Directory with the credential files below. Required by every `docker compose` command. `deploy/compose/init-credentials.sh` creates it and prints its path |
| `TELEGRAM_BOT_USERNAME` | Passed to the API, default empty |

The files in that directory are readable by you only. Each of them holds a **secret**, except `nats-users.conf`.

| File | Variables | Given to |
| --- | --- | --- |
| `postgres.env` | `POSTGRES_PASSWORD`, `POSTGRES_MIGRATE_PASSWORD`, `POSTGRES_APP_PASSWORD`, `POSTGRES_API_PASSWORD`, `POSTGRES_NOTIFIER_PASSWORD`, `POSTGRES_OPERATOR_PASSWORD` | PostgreSQL and the role step |
| `migrate.env` | `GOOSE_DBSTRING` | The migration tool, role `arb_migrate` |
| `database.env` | `POSTGRES_DSN` | The engine, role `arb_app` |
| `api.env` | `POSTGRES_DSN` | The API and `accessctl`, role `arb_api` |
| `notifier.env` | `POSTGRES_DSN` | The notifier, role `arb_notifier` |
| `operator.env` | `POSTGRES_DSN` | No service. For `partitionctl`, role `arb_operator` |
| `s3.env` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | The object store and `market-data` |
| `nats-market-data.env`, `nats-engine.env`, `nats-notifier.env` | `NATS_NKEY_SEED` | The service of that name |
| `nats-operator.seed` | The key itself, no variable | No service. For the [commands of the runbooks](../operations/runbooks.md#commands-for-nats) |
| `nats-users.conf` | The public keys of the four users and the name of their rights | NATS |
| `grafana.env` | `GF_SECURITY_ADMIN_PASSWORD`, `ALERT_WEBHOOK_URL` | Grafana: the password of `admin`, and where alerts go. The address is a placeholder until you [replace it](../guides/operator.md#monitoring) |
| `probe/api-key` | The key itself, no variable | The probe of the API. Empty until you [create a key](../guides/operator.md#monitoring) |

The Compose files set the rest themselves: `POSTGRES_USER`, `POSTGRES_DB`, `POSTGRES_INITDB_ARGS`, `POSTGRES_HOST_AUTH_METHOD`, `GOOSE_DRIVER` and `S3_BUCKET` for the containers of others, and the variables above for the services.

## Checks and acceptance runs

Set these on the command line of [`make`](make-targets.md). None is a secret.

| Variable | Default | Meaning |
| --- | --- | --- |
| `CI_SKIP` | empty | Names of `ci-local` steps to leave out, separated by spaces. An unknown name is an error |
| `CI_BASE` | `origin/dev` | Branch that the whitespace check compares with |
| `PYTHON` | `python3` | Python of `make qa-contracts` |
| `QA_REPORT` | `build/qa-contracts/report.json` | Report of `make qa-contracts` |
| `SQLC_IMAGE` | Pinned in the `Makefile` | Image of the SQL code generator |
| `SMOKE_EVIDENCE`, `LIFECYCLE_EVIDENCE`, `REPLAY_EVIDENCE`, `ACCESS_EVIDENCE`, `COVERAGE_EVIDENCE`, `CHANNELS_EVIDENCE`, `LOAD_EVIDENCE`, `ALERTS_EVIDENCE`, `K8S_EVIDENCE` | `.omo/evidence/qa-<name>` | Parent directory of the results of that run |
| `K8S_IMAGE_CACHE` | `~/.cache/arb-qa-k8s` | Where `make qa-k8s` keeps [the published images](../../deploy/helm/README.md#checks), about 1 GB. Empty: it keeps none and downloads them. CI does that |
| `SMOKE_REQUIRE_CLEAN` | `0` | `1`: the smoke run refuses a checkout with local changes. CI sets it |
| `CHANNELS_ONLY` | empty | Scenario numbers, for example `10,13`. Runs only these, without the browser part. Refused when `CI` is set |
| `LOAD_MODE`, `LOAD_RATE`, `LOAD_PROFILE`, `LOAD_MIN_FREE_GB`, `LOAD_DATA` | See [Load runs](../operations/load-runs.md) | Kind and size of a load run |
| `QA_TELEGRAM_LIVE` | empty | `1` or `guided`: `make qa-channels` also checks the real Telegram. `rehearsal`: the same steps against the double. See [Notifier](../decisions/notifier.md#local-verification) |
| `TELEGRAM_TEST_BOT_TOKEN_FILE`, `TELEGRAM_TEST_CHANNEL_ID`, `TELEGRAM_TEST_ACCOUNT_ID` | empty | Test bot (file with the token, **secret**), test channel and test account of the live run |
| `QA_TELEGRAM_PUBLIC` | empty | `1`: the live run also checks a public channel |
| `QA_TELEGRAM_PERSON` | `willing` | How the simulated person of a rehearsal behaves |

<details>
<summary>Variables that the acceptance scripts set for their own programs</summary>

Nobody sets these by hand. They are listed so that a name found in a script can be looked up.

| Variables | Used for |
| --- | --- |
| `QA_PG_PORT`, `QA_REDIS_PORT`, `QA_NATS_PORT`, `QA_S3_PORT`, `QA_VM_PORT`, `QA_WEB_PORT`, `QA_API_PORT`, `QA_FRONTEND_PORT` | Host ports, chosen by `qa/ports.sh` |
| `QA_PG_ADMIN_PASSWORD`, `QA_PG_MIGRATE_PASSWORD`, `QA_PG_APP_PASSWORD`, `QA_PG_API_PASSWORD`, `QA_PG_NOTIFIER_PASSWORD`, `QA_PG_OPERATOR_PASSWORD`, `QA_PG_ENGINE_B_PASSWORD`, `POSTGRES_ENGINE_B_PASSWORD`, `QA_S3_KEY`, `QA_S3_SECRET` | Random credentials of one run |
| `ENGINE_BIN`, `API_BIN`, `MARKET_DATA_BIN`, `ACCESSCTL_BIN`, `PARTITIONCTL_BIN`, `CHANNELS_BIN`, `LOAD_BIN` | Paths of the built programs |
| `ENGINE_DSN`, `API_DSN`, `NOTIFIER_DSN`, `OPERATOR_DSN`, `ENGINE_B_POSTGRES_DSN`, `POSTGRES_ADMIN_DSN` | One database login for each program, and the superuser |
| `QA_NATS_KEYS` | Directory with the NATS keys of one run, also of the user `verifier`, which exists only there. `qa/nats.sh` makes it |
| `NATS_ACCEPTED`, `NATS_REFUSED` | Directories of keys that NATS must accept or refuse after `make qa-k8s` changed them |
| `EVIDENCE_DIR`, `COVERAGE_DIR`, `QA_COMPOSE`, `REPLAY_TOPOLOGY_FILE` | Results, input files, Compose command |
| `CHANNELS_API_URL`, `CHANNELS_TELEGRAM_URL`, `CHANNELS_WEB_URL`, `CHANNELS_SECRETS`, `CHANNELS_REPORT`, `CHANNELS_INSTRUCTIONS`, `CHANNELS_COMPOSE`, `CHANNELS_OKX_PID`, `CHANNELS_CHROMIUM_PATH` | Parts of `make qa-channels` |
| `LOAD_API_ADDR`, `LOAD_WEB_URL`, `LOAD_PASSWORD`, `LOAD_DISKS`, `LOAD_PINNED`, `LOAD_CHROMIUM_PATH`, `LOAD_DATA_DIR`, `LOAD_SYSTEM_CPUS` | Parts of `make qa-load` |
| `SLICE_BASE_URL`, `SLICE_CHROMIUM_PATH` | Browser part of `make qa-slice` |
| `QA_RUNTIME`, `QA_REPORT_DIR`, `QA_USER` | Files, results and user of `make qa-alerts` |
| `BASE_SHA` | Base commit of the whitespace check in the workflow `stage-1.yml` |

</details>

## Go tests with real dependencies

Tests that need a database or a broker are skipped while their variable is unset. The acceptance runs set them. The tests empty tables and streams, so never point them at data you want to keep.

| Variable | Points to |
| --- | --- |
| `ARB_TEST_ENGINE_DSN` | Migrated PostgreSQL, role `arb_app` |
| `ARB_TEST_API_DSN` | The same database, role `arb_api` |
| `ARB_TEST_POSTGRES_ADMIN_DSN` | The same database, superuser |
| `ARB_TEST_NOTIFIER_DSN` | The same database, role `arb_notifier` |
| `ARB_TEST_OPERATOR_DSN` | The same database, role `arb_operator` |
| `QA_NATS_KEYS` and `NATS_URL` | NATS with JetStream and the users of `qa/nats.sh` |
| `ARB_TEST_REDIS_URL` | Volatile Redis |
| `ARB_TEST_LOAD_SIMULATION` | A duration such as `26h` (not a dependency): the load feeds are simulated that long |

`ARB_QAPROC_TEST_CHILD` and `ARB_NOTIFY_TEST_CHILD` are set by tests that start themselves as a second process.
