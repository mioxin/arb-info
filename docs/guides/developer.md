# Developer guide

This page takes you from a fresh checkout to a tested change. Read the [architecture overview](../architecture/overview.md) first: it explains the four services and the words used here.

## First run

You need Linux, Go 1.27.5, Node.js 22.22.1 with npm 9.2.0, Docker with Compose, and `jq`.

**1. Build and test.** No container is needed.

```sh
CGO_ENABLED=0 go build -trimpath -o build/ ./cmd/...
go test ./...
(cd frontend && npm ci && npm run build)
```

Tests that need a database or a broker are skipped here. The acceptance runs execute them.

**2. See one signal in the browser.** The slice stand replays a recorded case through the real engine, API handler and web page, without a login:

```sh
go run ./cmd/slice-stand -pace 60 -delay-start 15s
```

Open `http://127.0.0.1:8901` within 15 seconds. Within seconds signals open and are withdrawn again. Stop the stand with Ctrl+C.

**3. Start the whole system.** Follow [Start a local stack](operator.md#start-a-local-stack). It ends with an account and live synthetic signals from the API.

**4. Run the quick checks.**

```sh
make ci-quick
```

`make qa-channels` shows the complete web page with login and Telegram alerts, against a double of Telegram.

## Where things are

| Directory | Content |
| --- | --- |
| `cmd/` | One directory for each program: the services, the operator tools and the verifiers of the acceptance runs |
| `internal/` | All Go packages. The overview maps them to [the services](../architecture/overview.md#code-layout) |
| `frontend/` | Web page, React and TypeScript |
| `migrations/` | Database schema, numbered SQL files. `bootstrap/` creates the roles |
| `db/` | SQL queries from which Go code is generated |
| `docs/contracts/v1/` | The API and event contract: OpenAPI, JSON schemas, examples |
| `deploy/` | Compose files and sample configuration |
| `qa/` | Acceptance runs, one directory for each |
| `testdata/` | Recorded cases for books, pricing and the slice |
| `catalog.yaml` | Market catalog: venues, their rules and their admission |
| `docs/adr/`, `docs/decisions/` | Decisions and their reasons |

A main function only reads settings and calls a package. Shared start, health checks and shutdown are in `internal/service`.

## Test and check a change

```mermaid
flowchart LR
  edit[Change code] -->|after each step| quick["make ci-quick"]
  quick -->|part is touched| qa["make qa-‹area›"]
  qa -->|change is complete| local["make ci-local"]
  local -->|push| ci[CI on the pull request]
```

- Go tests live next to the code. Give time and randomness from outside: the engine, the books and the notifier take a clock, so their tests need no waiting.
- A test that needs PostgreSQL, NATS or Redis reads its address from an [`ARB_TEST_…` variable, or `QA_NATS_KEYS` for NATS,](../reference/configuration.md#go-tests-with-real-dependencies) and is skipped without it.
- An acceptance run starts the built programs and checks them from outside. Choose the one for your area in [Make targets](../reference/make-targets.md#acceptance-runs).
- After a failed acceptance run, open the newest directory under `.omo/evidence/qa-<area>/`. It holds the report and the log of each process.
- Pull requests go to the branch `dev`. The workflows run the same targets, see [CI](../reference/make-targets.md#ci-on-github).

## Add a migration

1. Create `migrations/<next number>_<name>.sql` with both parts:

   ```sql
   -- +goose Up
   ALTER TABLE arb.notify_rules ADD COLUMN note text;

   -- +goose Down
   ALTER TABLE arb.notify_rules DROP COLUMN note;
   ```

2. Think of the roles. Migrations run as `arb_migrate`. A new table, sequence or function is closed to every service. Grant each role what its queries need, as in `00009_service_roles.sql`, and add a row with the owning service to [db/privileges.md](../../db/privileges.md). Without the row or with other rights `make qa-access` fails.
3. Think of running services. An index or a table change blocks writers while it runs. Say in a comment how long this can take.
4. Change the queries if needed, then run `make sqlc`.
5. Run `deploy/compose/check-migrations.sh`. In a stack of its own it applies all migrations to an empty database, rolls back to version 6 and applies the rest again.

Never change a migration that is merged. Add another one.

## Generated database code

Queries are written in SQL, and [sqlc](https://sqlc.dev) turns them into typed Go functions. Do not edit the generated packages.

| Queries | Generated package |
| --- | --- |
| `db/queries` | `internal/history/historydb` |
| `db/access` | `internal/access/accessdb` |
| `db/partitions` | `internal/partition/partitiondb` |
| `db/notify` | `internal/notify/notifydb` |
| `db/api` | `internal/api/apidb` |
| `db/notifyapi` | `internal/notify/notifyapidb` |

Edit the `.sql` file, run `make sqlc` and commit both. `make ci-local` fails when the generated code does not match.

## Add an API route

1. Describe it in [`openapi.yaml`](../contracts/v1/openapi.yaml): path, security, answers. Adding is allowed within v1; [Compatibility](../contracts/v1/README.md#compatibility-and-verification) names the changes that are not.
2. Write the handler in the package that owns the data: `internal/api` for signals and history, `internal/notify/notifyapi` for rules and Telegram, `internal/access` for accounts.
3. Add an `access.Route` to the `Routes` function of that package:

   ```go
   {Pattern: "GET /v1/markets", Auth: access.AuthAny(access.ScopeRead), Handler: catalog.Markets()},
   ```

4. Choose who may call it. There is no default: a route without a rule stops the program at start, so nothing becomes public by accident.

   | Rule | Admits |
   | --- | --- |
   | `AuthPublic` | Everyone |
   | `AuthSession` | A web login |
   | `AuthAdmin` | The web login of an admin |
   | `AuthAny(scope)` | A web login, or an API key with that scope |
   | `AuthData` | As `AuthAny(read)`. Without a view in the request the caller's saved view applies |
   | `AuthStream` | As `AuthData`, for a long connection. It counts as a stream and is closed when access ends |

   The handler finds its caller with `access.PrincipalFrom`.
5. A route for an identity, such as a key or a Telegram account, takes a web login only.
6. Test the refused cases too: no login, wrong scope, another user's data. Then run `make qa-contracts` and `make qa-access`, or `make qa-channels` for rules and Telegram.

## Add an event type

Events between the engine and its consumers are signal changes on the stream `SIGNALS`.

1. Decide whether you need one. A new optional field in an existing event is simpler: the consumers ignore fields that they do not know (`internal/signals/event.go`), so the order of the update does not matter. Describe the field in the schema.
2. Define the schema in `docs/contracts/v1/events.schema.json`, with one valid and one invalid example under `examples/`.
3. Add the type and its decoding to `internal/signals`: the constant, `Encode` and `Decode`, the subjects of the stream and of the consumers in `stream.go`, and the list in `Delivery.Partition`.
4. Handle it in all three consumers: `internal/history`, `internal/projection` (Redis and the in-memory store) and `internal/notify`. The epoch rule in `internal/signals/fenced` must hold for it as well.
5. Run `make qa-contracts`, `make qa-lifecycle` and `make qa-channels`.

A consumer that does not know a type drops the message for good and logs `event terminated`. Deploy consumers that know it first.

## Add a venue

A venue needs two things: permission to use its data and code that reads its format. Today no venue has the permission, so new code runs on recorded cases and generated data only. Start with [Market admission](../market-admission.md).

1. Record the rules of the venue's order-book channel in `catalog.yaml` and a decision page like [okx.md](../decisions/okx.md): how a snapshot and the updates fit together, what proves a gap, what a reset looks like.
2. Create `internal/marketdata/<venue>` with the message format (`wire.go`), the book rules on top of `internal/marketdata/l2`, and the archive format (`archive.go`). A book that has lost a message must not be used until a new snapshot arrives, see [ADR 19](../adr/0019-books-fail-closed.md).
3. Register the format in `internal/marketdata/formats`: in `Registry` for replay and in `NewReducer` for the live loop.
4. Teach the generator to write it: `newEncoder` and `Formats` in `internal/marketdata/synthetic/encode.go`. `market-data` refuses a format that the generator or the replay does not know.
5. Write recorded cases by hand under `testdata/book-replay/<venue>/`: clean start, gap, reconnect. Add the venue to `cmd/book-verify` and to the loop in `qa/book/run.sh`, then run `make qa-book`.
6. Add the market to a [feeds file and the topology](../reference/files.md), with its fees in each preset.
7. Run `make qa-replay` and `make qa-coverage`.

A connection to a real venue does not exist yet. [ADR 18](../adr/0018-native-exchange-adapters.md) says how it is to be built.

## Change the web page

`npm test` and `npm run build` in `frontend/` check the types and the tests. The page has no server of its own for data: it calls `/v1` on its own address, so for a manual test use the slice stand or `make qa-channels`. [Web page](../architecture/web.md) explains its rules, for example that amounts stay text and are never turned into floating-point numbers.

## Before you ask for a review

- `make ci-local` passes, and no step was skipped without a reason you can name.
- A new setting is in [Configuration](../reference/configuration.md), a new limit in [Limits](../reference/limits.md), a new failure in [Runbooks](../operations/runbooks.md).
- A decision that others must know has a record in `docs/adr/`. Copy `docs/adr/template.md`.
- No secret, token or real account is in the code, the tests or the logs.
