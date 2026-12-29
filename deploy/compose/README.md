# Local storage and broker

Run from the repository root with Docker Engine, Compose v2.17 or later, OpenSSL and Go. Choose a private Compose project name if several checkouts share the host. All datastore ports are reachable only on the project network by default.

```sh
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
docker compose config --quiet
docker compose up -d --wait postgres redis nats victoriametrics s3
docker compose run --rm --no-deps provision-roles
docker compose run --rm --no-deps migrate
docker compose ps
```

The initializer creates credentials under a new private directory in `/tmp` and prints only its path. It writes separate environment files with mode 0600: `postgres.env` for the database server and role provisioning, `migrate.env` for Goose, `s3.env`, and one file with a DSN per login: `database.env` (engine), `api.env`, `notifier.env` and `operator.env`. `grafana.env` and `probe/api-key` belong to the [monitoring](../../docs/guides/operator.md#monitoring). `nats-market-data.env`, `nats-engine.env` and `nats-notifier.env` hold the key of each service for NATS, `nats-operator.seed` that of the operator, and `nats-users.conf` the public keys for the server. No service gets `operator.env`; it is for `partitionctl` in the operator's shell. `accessctl` uses `api.env`. Keep the same directory and exported variable when reusing volumes; fresh passwords will not match existing roles. For a longer-lived local stack, move the directory to a private location outside the checkout and export its new absolute path. Use `config --quiet` for validation because expanded configuration can contain credentials.

| Service | Address within the Compose network | Persistent contents or role |
| --- | --- | --- |
| PostgreSQL | `postgres:5432`, database `arb` | Application schema and Goose migration ledger |
| Role provisioning | One-shot `provision-roles` service, superuser `arb` | Runs `deploy/compose/provision-roles.sql` before every migration |
| Goose | One-shot `migrate` service, role `arb_migrate` | Runs numbered SQL files in `/migrations` after PostgreSQL is ready |
| Redis | `redis:6379` | Signal projection; deliberately volatile (no RDB/AOF, `noeviction`, tmpfs) so a restart starts a new projection epoch |
| NATS | `nats:4222` with [one user per service](../../docs/architecture/data.md#who-may-do-what-in-nats), monitoring `http://nats:8222/healthz?js-enabled-only=true` | JetStream uses the `nats-data` volume |
| VictoriaMetrics | `http://victoriametrics:8428`, readiness `/health` | Local numeric time series with 30-day retention |
| blackbox_exporter | `http://blackbox:9115`, only with `deploy/compose/monitoring.yaml` | Asks the API for the signals with a key, no data |
| Grafana | `http://grafana:3000` and a random port of `127.0.0.1`, only with `deploy/compose/monitoring.yaml` | Dashboards and alerts, no data |
| SeaweedFS | `http://s3:8333`, region `us-east-1` | S3 path-style access to bucket `arb-archive`; the probe signs a real bucket request. The flags in `compose.yaml` stop the usage statistics for its developers and the parts that S3 does not need. The admin server cannot be switched off and listens on loopback only |

PostgreSQL provisions roles on first initialization. Only the `postgres` container receives the bootstrap superuser credentials (`arb`). Goose uses the separate, non-superuser `arb_migrate` account to create and own the `arb` schema and `public.goose_db_version`. Every service logs in with a role of its own: the engine as `arb_app`, the API as `arb_api`, the notifier as `arb_notifier`; `partitionctl` uses `arb_operator`. `db/privileges.md` lists what each role may do. None can create objects, alter the schema, or read or write the Goose ledger, and a new table is closed to all of them until its migration grants rights. The sessions of `arb_notifier` have timeouts that end a frozen process's statements and transactions after 5 s. Roles added after the initdb bootstrap are created by `provision-roles`, an idempotent superuser step that `migrate` waits for, on fresh and on existing volumes alike; migrations 00007 and 00009 refuse to run without it. PostgreSQL-dependent services wait for `migrate` to complete successfully; use their application probes for ongoing availability.

To let the `api` service of `deploy/compose/apps.yaml` issue Telegram binding links, export `TELEGRAM_BOT_USERNAME` (the bot's public username, without `@`) before starting it. It must be the bot whose token the notifier holds: the API cannot check this, and with another name the links would send users' binding tokens to that other bot. Without it `POST /v1/telegram/binding` answers `503`; a malformed value stops the service at start. It is not a secret, and the API never receives the bot token.

Volumes initialized by the older, single-login configuration do not run the role bootstrap again. For disposable data, start with a fresh Compose project or remove the old volumes explicitly. If the data must be retained, back it up and have a PostgreSQL administrator provision the roles and transfer ownership of the `arb` schema and Goose ledger before switching credentials.

### Upgrade to one role per service (migration 00009)

Before migration 00009 the API and the operator tools logged in as `arb_app`, like the engine. To upgrade a stack with data, run these steps from the checkout of the new release, with the project name of the stack and `COMPOSE_FILE=compose.yaml:deploy/compose/apps.yaml` exported. If the new release has another image of SeaweedFS or VictoriaMetrics, first follow [the steps for these stores](#upgrade-seaweedfs-or-victoriametrics): step 4 below starts all services, these two included.

1. Add the two new logins to the credentials directory. Keep every other password:

   ```sh
   (umask 077; cd "$ARB_LOCAL_ENV_DIR"
   for role in api operator; do
       password=$(openssl rand -hex 32)
       printf 'POSTGRES_%s_PASSWORD=%s\n' "$(echo $role | tr a-z A-Z)" "$password" >> postgres.env
       printf 'POSTGRES_DSN=postgres://arb_%s:%s@postgres:5432/arb?sslmode=disable\n' "$role" "$password" > "$role.env"
   done)
   ```

2. Stop the API and the notifier with `docker compose stop api notifier`. Their previous release loses its rights with the migration. The engine can keep running.
3. Run `docker compose run --rm migrate`, which creates the roles first. **Compose recreates the `postgres` container here**, because step 1 changed `postgres.env`. The data volume stays. The engine loses the database for some seconds: it is not ready meanwhile, keeps its partitions, and reconnects by itself. An outage longer than `OWNERSHIP_GRACE` (60 s) makes it stop its partitions until the database is back.
4. Start the new release with `docker compose up -d --build --wait`. The API now reads `api.env`.
5. Give `arb_app` a new password, because the API host knew the old one:
   1. Stop the engine with `docker compose stop arbitrage-engine`, so that it releases its partitions while it can still reach the database. An engine that could not do this makes its successor wait longer than `OWNERSHIP_GRACE`, and `up --wait` fails meanwhile.
   2. Use `\password arb_app` in a `psql` session of the superuser: `docker compose exec postgres psql -U arb -d arb`. It sends only a hash, so the password does not reach the server log.
   3. Update `POSTGRES_APP_PASSWORD` in `postgres.env` and the DSN in `database.env`.
   4. Run `docker compose up -d --wait`. It recreates `postgres` once more, so the API and the notifier lose the database for some seconds.

To roll back, run `docker compose stop api notifier arbitrage-engine`, then `docker compose run --rm migrate down-to 8`, both still from the checkout of the new release: the previous one does not contain migration 00009. If the previous release has an older VictoriaMetrics, [restore its volume](#upgrade-seaweedfs-or-victoriametrics) before you go on. Then start the previous release from its own checkout with the same credentials directory; its API reads `database.env`. Migration 00009 then restores the rights of migration 8 exactly. The two roles stay without rights on tables; `DROP OWNED BY arb_api, arb_operator; DROP ROLE arb_api, arb_operator` removes them.

### Upgrade to one NATS user per service

Older versions of NATS here accepted everyone. A credentials directory from then has no keys. From the checkout of the new release:

1. Add the keys. The passwords stay as they are:

   ```sh
   deploy/nats/create-keys.sh "$ARB_LOCAL_ENV_DIR"
   ```

2. Replace NATS and the services together, with the [alias of the guide](../../docs/guides/operator.md#start-a-local-stack): `arb up -d --build --wait`. If a migration is due, run it first.

The services of the old release have no key, so no signals arrive from the restart of NATS until the new services run. The stream and the positions of its consumers stay.

To go back, start NATS and the services from the checkout of the old release, again together: a service with a key does not start on a NATS without users. The old release ignores the additional files.

No automatic check covers these steps. They were tried once by hand, with the change of keys below: the stream and the positions stayed.

### Change the keys of NATS

NATS restarts too, because it takes new keys only then. Signals pause for a few seconds:

```sh
rm "$ARB_LOCAL_ENV_DIR"/nats-*.env "$ARB_LOCAL_ENV_DIR"/nats-operator.seed "$ARB_LOCAL_ENV_DIR"/nats-users.conf
deploy/nats/create-keys.sh "$ARB_LOCAL_ENV_DIR"
arb up -d --force-recreate --wait nats market-data arbitrage-engine notifier
```

The old keys are refused from then on. On Kubernetes, [the change of all passwords](../helm/README.md#change-the-passwords) includes the keys and lets NATS accept both for a while.

### Upgrade SeaweedFS or VictoriaMetrics

Tested with SeaweedFS 4.55 to 4.59 and VictoriaMetrics v1.157.0 to v1.159.0, there and back. For other versions read the release notes first, above all what they say about a downgrade.

Signals are not affected while the stores are away. The archive and the series keep a hole for that time. **Make the backup before you start anything of the new release:** starting `market-data` also starts the new stores. The commands need `ARB_LOCAL_ENV_DIR`, also in a new shell. `project` is the project name of the stack; `arbanalytics` is the default.

1. Stop the stores, copy their volumes to a new directory and check the copies:

   ```sh
   project=arbanalytics
   backup=$(mktemp -d "$HOME/arb-stores.XXXXXXXX")
   (
       set -e
       docker compose -p "$project" stop s3 victoriametrics
       for volume in archive-data metrics-data; do
           docker volume inspect "${project}_$volume" > /dev/null
           docker run --rm -v "${project}_$volume:/from:ro" -v "$backup:/to" alpine:3.25.0 \
               sh -c "tar -C /from -czf /to/$volume.tgz . && tar -tzf /to/$volume.tgz > /dev/null"
       done
       echo "Backup complete: $backup"
   )
   ```

   **Go on only if the last line says `Backup complete`,** and note the directory. After an error the old stores can be started again.
2. From the checkout of the new release run `docker compose -p "$project" up -d --wait s3 victoriametrics`.
3. Replay a time before the upgrade with [`l2-replay`](../../docs/reference/command-line.md#l2-replay), and query a series over the same time. The stores have no port on the host, so run the tool in a container on their network, as the [operator guide](../../docs/guides/operator.md#start-a-local-stack) does with `accessctl`, but with `s3.env` and [its variables](../../docs/reference/configuration.md#operator-tools). Keep the backup until you are sure that you will not go back.

**To go back,** use the checkout of the previous release, and do not start anything of it before the stores are ready for it:

- **SeaweedFS** 4.55 reads and writes the volume of 4.59. Nothing is lost, and no backup is needed. It logs a warning about `vacuumedMaxFileKey`, which had no effect in the test.
- **VictoriaMetrics** needs the backup, and **all samples since the backup are lost**. Without the backup v1.157.0 starts and may even look complete, but it depends on its cache for every series that the new version saw first, or saw first in a calendar month. When the cache is gone, these samples cannot be found any more.

This stops both stores and restores the volume of VictoriaMetrics. Enter the directory of step 1. The old content is deleted only after the backup has been read without an error:

```sh
project=arbanalytics
backup=$HOME/arb-stores.REPLACE_ME
(
    set -e
    docker compose -p "$project" stop s3 victoriametrics
    docker volume inspect "${project}_metrics-data" > /dev/null
    docker run --rm -v "${project}_metrics-data:/to" \
        --mount "type=bind,src=$backup,dst=/from,readonly" alpine:3.25.0 \
        sh -c 'tar -tzf /from/metrics-data.tgz > /dev/null &&
            find /to -mindepth 1 -delete && tar -C /to -xzf /from/metrics-data.tgz'
    echo "Restore complete"
)
```

If the last line says `Restore complete`, start the stores with `docker compose -p "$project" up -d --wait s3 victoriametrics`. Never change `-disablePerDayIndex` of VictoriaMetrics on a volume with data: existing series would no longer be found.

### Migration check

Run `deploy/compose/check-migrations.sh` to apply migrations in a fresh project and test the runtime role with SQL. It also upgrades databases at migrations 6 and 8: without provisioning the migration must fail with its instruction, and provisioning twice must change nothing. Rolling back 00009 must restore every earlier right, and after rolling back 00007 no right of the later roles may remain, so that they can be dropped. The server logs every statement and duration from its first start on, and no password may appear in that log. The check forces PostgreSQL container replacement on the same named volume, asserts that the container ID changes, and checks the schema, ledger, and application data before rerunning Goose. It then checks that the rerun changes none of that state. Run future migrations with `docker compose run --rm migrate`, which provisions the roles first.

The check logs its project name and attempts teardown on success, failure, INT, or TERM. If Compose teardown fails, it preserves the credential directory and logs its path. From the repository root, use the values printed by the failed run to retry cleanup; remove the directory only after Compose teardown succeeds:

```sh
export ARB_LOCAL_ENV_DIR=/tmp/arb-local.REPLACE_ME
docker compose -p arb-migration-replace-me down --volumes --rmi local --remove-orphans
```

Use `docker compose down` to stop the regular local project and keep its volumes. When finished with its data, `docker compose down --volumes` removes the project's named volumes. Then remove its matching private credentials directory.
