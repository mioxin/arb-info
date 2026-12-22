# Local storage and broker

Run from the repository root with Docker Engine, Compose v2.17 or later and OpenSSL. Choose a private Compose project name if several checkouts share the host. All datastore ports are reachable only on the project network by default.

```sh
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
docker compose config --quiet
docker compose up -d --wait postgres redis nats victoriametrics s3
docker compose run --rm --no-deps provision-roles
docker compose run --rm --no-deps migrate
docker compose ps
```

The initializer creates credentials under a new private directory in `/tmp` and prints only its path. It writes separate PostgreSQL, application DSN, notifier DSN, Goose and S3 environment files with mode 0600. Keep the same directory and exported variable when reusing volumes; fresh passwords will not match existing roles. For a longer-lived local stack, move the directory to a private location outside the checkout and export its new absolute path. Use `config --quiet` for validation because expanded configuration can contain credentials.

| Service | Address within the Compose network | Persistent contents or role |
| --- | --- | --- |
| PostgreSQL | `postgres:5432`, database `arb` | Application schema and Goose migration ledger |
| Role provisioning | One-shot `provision-roles` service, superuser `arb` | Runs `deploy/compose/provision-roles.sql` before every migration |
| Goose | One-shot `migrate` service, role `arb_migrate` | Runs numbered SQL files in `/migrations` after PostgreSQL is ready |
| Redis | `redis:6379` | Signal projection; deliberately volatile (no RDB/AOF, `noeviction`, tmpfs) so a restart starts a new projection epoch |
| NATS | `nats:4222`, monitoring `http://nats:8222/healthz?js-enabled-only=true` | JetStream uses the `nats-data` volume |
| VictoriaMetrics | `http://victoriametrics:8428`, readiness `/health` | Local numeric time series with 30-day retention |
| SeaweedFS | `http://s3:8333`, region `us-east-1` | S3 path-style access to bucket `arb-archive`; the probe signs a real bucket request |

PostgreSQL provisions roles on first initialization. Only the `postgres` container receives the bootstrap superuser credentials (`arb`). Goose uses the separate, non-superuser `arb_migrate` account to create and own the `arb` schema and `public.goose_db_version`. PostgreSQL-dependent apps receive only the `arb_app` login, which can connect and use application tables (SELECT, INSERT, UPDATE, DELETE) and sequences but cannot create objects, alter the schema, or write the Goose ledger. The runtime-grants migration sets default privileges for objects created in `arb` by `arb_migrate`. The notifier logs in as `arb_notifier`, with only the grants of migration 00007 and session timeouts that end a frozen process's statements and transactions after 5 s; `arb_app` cannot write the notifier's state. Roles added after the initdb bootstrap are created by `provision-roles`, an idempotent superuser step that `migrate` waits for, on fresh and on existing volumes alike; migration 00007 refuses to run without it. PostgreSQL-dependent services wait for `migrate` to complete successfully; use their application probes for ongoing availability.

To let the `api` service of `deploy/compose/apps.yaml` issue Telegram binding links, export `TELEGRAM_BOT_USERNAME` (the bot's public username, without `@`) before starting it. It must be the bot whose token the notifier holds: the API cannot check this, and with another name the links would send users' binding tokens to that other bot. Without it `POST /v1/telegram/binding` answers `503`; a malformed value stops the service at start. It is not a secret, and the API never receives the bot token.

Volumes initialized by the older, single-login configuration do not run the role bootstrap again. For disposable data, start with a fresh Compose project or remove the old volumes explicitly. If the data must be retained, back it up and have a PostgreSQL administrator provision the roles and transfer ownership of the `arb` schema and Goose ledger before switching credentials.

Run `deploy/compose/check-migrations.sh` to apply migrations in a fresh project and test the runtime role with SQL. It also upgrades a database at migration 6: without provisioning the migration must fail with its instruction; provisioning twice must change nothing and keep the notifier password out of a statement-logging server's log; after rolling back 00007, `DROP OWNED BY arb_notifier; DROP ROLE arb_notifier` must succeed. The check forces PostgreSQL container replacement on the same named volume, asserts that the container ID changes, and checks the schema, ledger, and application data before rerunning Goose. It then checks that the rerun changes none of that state. Run future migrations with `docker compose run --rm migrate`, which provisions the roles first.

The check logs its project name and attempts teardown on success, failure, INT, or TERM. If Compose teardown fails, it preserves the credential directory and logs its path. From the repository root, use the values printed by the failed run to retry cleanup; remove the directory only after Compose teardown succeeds:

```sh
export ARB_LOCAL_ENV_DIR=/tmp/arb-local.REPLACE_ME
docker compose -p arb-migration-replace-me down --volumes --rmi local --remove-orphans
```

Use `docker compose down` to stop the regular local project and keep its volumes. When finished with its data, `docker compose down --volumes` removes the project's named volumes. Then remove its matching private credentials directory.
