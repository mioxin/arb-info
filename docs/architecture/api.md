# api

Serves everything a browser or an API client asks for: accounts, current signals, the live stream, history, alert rules and the Telegram link of a user.

| | |
| --- | --- |
| Inputs | HTTP requests, the projection in Redis, topology file |
| Outputs | JSON and WebSocket frames, rows in PostgreSQL |
| State | A copy of the projection, open streams and rate limits in memory. Everything else in PostgreSQL |
| HTTP | `/health`, `/ready`, `GET /metrics` and the `/v1` endpoints of the [contract](../contracts/v1/README.md). Only `/v1` is public |
| Settings | [Configuration](../reference/configuration.md#api) |

Several replicas can run side by side. The API does not read NATS and never calls Telegram.

## Parts of the process

```mermaid
flowchart LR
    client["Client"]
    guard["access<br/>who is it, what may they do"]
    signals["api<br/>signals and stream"]
    reads["api<br/>history, presets, markets"]
    notifyapi["notify/notifyapi<br/>rules, bindings, channel"]
    mirror["Projection mirror"]
    sweep["Stream sweep<br/>every second"]
    redis["Redis"]
    pg["PostgreSQL"]

    client -->|"cookie or bearer key"| guard
    guard -->|"checked request"| signals
    guard -->|"checked request"| reads
    guard -->|"checked request"| notifyapi
    guard -->|"looks up credential"| pg
    redis -->|"snapshot, then changes"| mirror
    signals -->|"subscribes to one view"| mirror
    reads -->|"reads history"| pg
    notifyapi -->|"writes rules, tokens"| pg
    sweep -->|"re-checks open streams"| pg
    sweep -->|"closes revoked streams"| signals
```

## Current signals and the stream

Each replica keeps a *mirror*, a complete copy of the projection. It loads a snapshot from Redis and then follows the change log. A read error, a missing log entry or a new projection epoch makes it load a new snapshot. Requests are answered from the mirror, so clients put no load on Redis.

`GET /v1/signals` returns the snapshot of one view. `GET /v1/stream` sends the same snapshot as its first WebSocket frame and then each change of that view, numbered without gaps. The view comes from the query, else from the user's saved settings, else from the default in the topology file.

A client that reads too slowly is disconnected once 256 frames wait for it. It reconnects and starts from a snapshot. No client can slow the others down.

## Accounts and access

| Credential | Prefix | For | Lifetime |
| --- | --- | --- | --- |
| Invitation | `arbi_` | One registration | At most 7 days |
| Session | `arbs_` | Browser, in the cookie `__Host-arb_session` | 12 hours |
| API key | `arbk_` | Programs, as a bearer token | Until revoked, at most 10 active per user |
| Binding token | `arbt_` | Linking a Telegram account | 10 minutes, one use |

All four are 256-bit random values. The database stores only their SHA-256 hash. Passwords are hashed with Argon2id.

- Data endpoints accept a session or a key. A key needs the `read` or `settings` scope, and its owner needs the `api` grant.
- Keys, sessions, Telegram links and all admin functions need a session. A leaked key therefore cannot create another key.
- Admin endpoints also need the role `admin`.
- Taking the `api` grant away revokes all keys of that user for good.

An open stream was checked only when it was opened. The *stream sweep* therefore re-checks all open streams every second in one query. See [key revocation](flows.md#key-revocation).

## Failure behaviour

| Failure | What happens |
| --- | --- |
| PostgreSQL lost | Requests that need an account get `503`, never `401`. Open streams close with code `1011` after about 3 seconds, because access can no longer be checked |
| Redis lost | The mirror is not ready, `/v1/signals` and new streams answer `503`. It retries every 500 ms |
| NATS lost | `/ready` answers 503 in the shipped Compose setup, because it probes NATS there. The API itself keeps serving; signals run out |
| Too many requests of one user | `429` with `Retry-After`. Limits are counted per replica and in memory, so a restart clears them. Logout and revoking still work |
| 200 streams open in one replica | New streams get `503` with `Retry-After`, the open ones go on. See [ADR 0067](../adr/0067-request-and-stream-limits.md) |

Three connection pools keep slow work away from critical work: 8 connections for requests, 1 for the stream sweep, 4 for the long lists (history and deliveries).

Once an hour the API deletes sessions and invitations that expired, and keys that were revoked, more than 7 days ago. It also cleans up binding tokens and deleted rules.

## Main packages

| Package | Purpose |
| --- | --- |
| `internal/lifecycle` | Wiring (`NewAPI`), background tasks |
| `internal/access` | Accounts, credentials, rate limits, route guard, stream sweep |
| `internal/api` | Signals, stream, history, presets, markets, clock |
| `internal/projection` | The mirror |
| `internal/notify/notifyapi` | Telegram link, channel requests, rules, delivery log |
| `internal/topology` | Which views exist |

Related: [access decision](../decisions/access.md), [ADR 0030](../adr/0030-api-mirrors-and-resync.md), [ADR 0035](../adr/0035-stream-revocation-fails-closed.md), [ADR 0055](../adr/0055-api-never-calls-telegram.md), [integration examples](../api/README.md).
