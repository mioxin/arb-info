# Integrating with the ArbAnalytics API

The REST and WebSocket contract is in [docs/contracts/v1](../contracts/v1/README.md) and its [OpenAPI document](../contracts/v1/openapi.yaml). This page shows how a program uses it with a platform key; the [examples](examples) are runnable.

## Credentials

A program authenticates with a platform key (`arbk_…`) in the `Authorization: Bearer` header, never in the URL. An account holding the `api` grant issues keys from its web session (`POST /v1/keys`, shown once); a key with the `read` scope reads data, and one with `settings` may also change the saved view, manage the account's alert rules (`/v1/rules`) and read their deliveries (`/v1/deliveries`). A key cannot manage keys or reach admin endpoints. When a key, its grant or its account is revoked, the next request answers `401` and an open stream closes with code `4401`.

## REST: [rest.sh](examples/rest.sh)

```sh
ARB_API_KEY=arbk_... ARB_BASE_URL=http://127.0.0.1:8080 docs/api/examples/rest.sh
```

It reads the presets (`GET /v1/presets`: budget sizes, the quote asset, the fee source and its review date), the current snapshot of one view (`GET /v1/signals`), three history pages of that view and the last hour of history (`GET /v1/history`), the server clock (`GET /v1/clock`) and the saved view (`GET /v1/settings`; with `ARB_SETTINGS_PRESET` and `ARB_SETTINGS_SIZE` it saves a new one through `PUT /v1/settings`).

History is newest first. Each page carries `next`, an opaque token for the following page, passed back unchanged as `after`; `null` marks the last page. Filters (`preset_version`, `requested_quote`, `asset_id`, `from_ms`, `to_ms`) apply to every page and must stay the same while paging. Paging never repeats a change, but history is not a tail: changes committed while you page normally appear only on a new first page, and a change committed concurrently with a page may appear on a later page of the same pass or be missed by it. Follow live changes on the stream.

## WebSocket: [wsclient](examples/wsclient/main.go)

```sh
ARB_API_KEY=arbk_... go run ./docs/api/examples/wsclient -url http://127.0.0.1:8080 \
    -preset demo-preset-1 -size 100 -asset synthetic:BTC -min-net 0.5
```

It subscribes to `GET /v1/stream` for one view and prints one line per event (`snapshot …`, `change …`, `resnapshot …`, `reconnect …`, `closed code=4401 …`). The rules it implements:

- The first frame is a `stream.snapshot.v1`; it replaces the local view. A later snapshot on the same connection replaces it again.
- A `stream.change.v1` is applied only at the next integer cursor of the same epoch. A repeated or older cursor is ignored. A skipped cursor or a different epoch means the local state is incomplete: the client reconnects and starts from a new snapshot.
- Changing the view (type `view <preset> <size>` on standard input) opens a new subscription, which starts from its own snapshot. Cursors of different views are never compared.
- Close code `4401` (access revoked) is final: the client stops. Code `1011` (access unverifiable), a dropped connection, a `429` or a `503` is retried with full-jitter exponential backoff (up to 30 s), which starts after the `Retry-After` of the answer (at most 60 s), so a database failover does not become a synchronized reconnect storm.
- Filters the server does not offer, such as the base asset or a minimum net profit, are applied by the client to the view it receives. A signal past its `expires_at_ms` is no longer shown; `GET /v1/clock` gives the server time to measure the client's clock offset.
