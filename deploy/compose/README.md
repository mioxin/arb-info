# Local storage and broker

Run from the repository root with Docker Engine, Compose v2.17 or later and OpenSSL. Choose a private Compose project name if several checkouts share the host. All datastore ports are reachable only on the project network by default.

```sh
ARB_LOCAL_ENV_DIR=$(deploy/compose/init-credentials.sh)
export ARB_LOCAL_ENV_DIR
docker compose config --quiet
docker compose up -d --wait postgres redis nats victoriametrics s3
docker compose run --rm --no-deps migrate
docker compose ps
```

The initializer creates credentials under a new private directory in `/tmp` and prints only its path. It writes separate PostgreSQL, application DSN, Goose and S3 environment files with mode 0600. Keep the same directory and exported variable when restarting existing volumes. A fresh PostgreSQL password will not authenticate against a previously initialized volume. For a longer-lived local stack, move the directory to a private location outside the checkout and export its new absolute path. Compose resolves service-specific credentials at startup. Use `config --quiet` for validation because expanded configuration can contain credentials.

| Service | Address within the Compose network | Persistent contents or role |
| --- | --- | --- |
| PostgreSQL | `postgres:5432`, database and user `arb` | Application schema and Goose migration ledger |
| Goose | One-shot `migrate` service | Runs numbered SQL files in `/migrations` after PostgreSQL is ready |
| Redis | `redis:6379` | Local projection and cache |
| NATS | `nats:4222`, monitoring `http://nats:8222/healthz?js-enabled-only=true` | JetStream uses the `nats-data` volume |
| VictoriaMetrics | `http://victoriametrics:8428`, readiness `/health` | Local numeric time series with 30-day retention |
| SeaweedFS | `http://s3:8333`, region `us-east-1` | S3 path-style access to bucket `arb-archive`; the probe signs a real bucket request |

The baseline creates the `arb` namespace in a transaction. Goose records applied versions in `public.goose_db_version`. PostgreSQL-dependent services can use Compose's `service_completed_successfully` condition on `migrate`; other services can wait for the corresponding datastore's `service_healthy` condition. Use the application probes for ongoing availability.

To verify migration on an empty database and after a restart, run `deploy/compose/check-migrations.sh`. It creates a uniquely named project, checks the empty database, applies the schema, restarts PostgreSQL and applies the migration again. It verifies that the same namespace and single baseline version survive. It removes its own temporary project and credentials at exit. Run future migrations with `docker compose run --rm migrate`.

Use `docker compose down` to stop the regular local project and keep its volumes. When finished with its data, `docker compose down --volumes` removes the project's named volumes. Then remove its matching private credentials directory.
