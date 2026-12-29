# Metrics

Each service answers `GET /metrics` on its HTTP port with its metrics in the text format of Prometheus. [The monitoring](../guides/operator.md#monitoring) collects them every 15 seconds and raises alerts. To look at them directly, ask the port of a service:

```sh
curl -s "http://$(docker compose port arbitrage-engine 8080)/metrics"
```

**`/metrics` has no login and must not be public.** The public address of the API is the prefix `/v1/`, and `/metrics` is outside of it. `make qa-channels` and `make qa-k8s` check that the public address does not show it. On Kubernetes the [network policies](../../deploy/helm/README.md#who-may-connect) let only VictoriaMetrics connect to this port, and to that of the API also Traefik and the probe.

## Reading the tables

- Every value belongs to one process. A counter starts at 0 when the process starts, so use `rate` or `increase`.
- A metric with "timestamp" in its name is a Unix time in seconds, and 0 means "never". Its age is `time()` minus the value.
- Labels only take the values listed here, or names from the [feeds and topology files](files.md). No label holds a user, a key, an address, a message ID or a path. `make qa-smoke` compares the output of the running services with the list in `internal/metrics/metricscheck`.

## Every service

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `arb_clock_timestamp_seconds` | gauge |  | The time of this process when it answered. Minus `timestamp(…)` of the same metric it is the distance to the clock of VictoriaMetrics, plus the time that the answer took. The rule "Clocks differ" compares the processes with each other |
| `arb_expected_processes` | gauge |  | How many processes of this service should run, from [`EXPECTED_PROCESSES`](configuration.md#every-service). The rule "Service down" compares it with those that answer |
| `arb_http_request_duration_seconds` | histogram | `code`, `route` | Time to answer a request under `/v1/`. `route` is the pattern, such as `DELETE /v1/keys/{id}`, or `unmatched` for a request that fits no route or was refused before a route was looked up. A stream counts once, with the code 101, when it opens. `/health`, `/ready`, `/status` and `/metrics` are not counted. The notifier has no such routes |
| `arb_readiness_check_up` | gauge | `check` | 1 when the check passed at the last request of `/ready`. `application` is the service itself, `http` all of `READINESS_URLS` together, then `postgres`, `redis` and `s3` where they are configured. Something must ask `/ready` regularly, as Compose and Kubernetes do. A check fails after 1 s without an answer. A caller that also gives up after 1 s, as in Compose, can leave the old value in place for a few requests; once the value is 0, it stays 0 until the check passes |
| `arb_nats_connected` | gauge | `connection` | 1 while the connection to NATS is up: `market-data`, `notifier`, and for the engine `publisher` and `consumers` |
| `arb_nats_reconnects_total` | counter | `connection` | Times the connection was lost and made again |
| `arb_nats_refused_total` | counter | `connection` | Messages, subscriptions and logins that NATS refused, because the user has no right to them or its key is unknown |
| `arb_db_pool_connections_in_use` | gauge | `pool` | PostgreSQL connections in use: `engine`, `notifier`, and for the API `requests`, `streams` (the check of open streams) and `history` (the long lists) |
| `arb_db_pool_connections_max` | gauge | `pool` | Size of the pool |
| `arb_db_pool_wait_seconds_total` | counter | `pool` | Time spent waiting because no connection was idle |
| `arb_consumer_pending_messages` | gauge | `consumer` | Messages of the stream `SIGNALS` that the consumer has not received yet: `history` and `projection` from the engine that holds the consumer role, read every 30 seconds, and `notifier` from the leader |

The metrics `go_…` and `process_…` come from the client library: memory, goroutines, garbage collection, CPU time, open files and the start time.

`market-data` has no PostgreSQL pool, the API no connection to NATS.

## market-data

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `arb_market_last_record_timestamp_seconds` | gauge | `exchange`, `instrument` | Receive time of the last record that the book accepted |
| `arb_market_rejected_records_total` | counter | `exchange`, `instrument` | Records that the book refused |
| `arb_market_book_states_total` | counter | `exchange`, `instrument` | New book states published to the engines, without repetitions |
| `arb_archive_segments_total` | counter | `exchange`, `instrument`, `result` | Archive segments: `written`, `failed` or `dropped` |
| `arb_archive_incomplete_seconds_total` | counter | `exchange`, `instrument` | Market time that is missing in the archive |
| `arb_archive_last_success_timestamp_seconds` | gauge | `exchange`, `instrument` | When a segment was stored last |
| `arb_archive_prune_failures_total` | counter |  | Failed attempts to delete old segments |
| `arb_metric_samples_dropped_total` | counter |  | Market samples lost because the buffer was full. Only with `METRICS_URL` |
| `arb_metric_pushes_failed_total` | counter |  | Failed pushes of market samples. Only with `METRICS_URL` |

Prices, spread, depth and the state of the book are not here. `market-data` [pushes them](../architecture/data.md#victoriametrics-series) once a second with the time of the record. A collector could not do that: it sees one value for each visit, at the time of the visit. The two sets do not overlap.

## arbitrage-engine

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `arb_partition_serving` | gauge | `partition` | 1 while this engine serves the partition. Every engine shows every partition of the topology and the consumer role `__consumers__` |
| `arb_ownership_last_poll_timestamp_seconds` | gauge |  | Last successful look at the ownership table |
| `arb_engine_book_delay_seconds` | histogram |  | Time from the receipt of a ready book in `market-data` until its signals were calculated. The two clocks may differ |
| `arb_engine_merged_books_total` | counter |  | Book states that a newer one replaced before the calculation |
| `arb_engine_late_books_total` | counter |  | Book states that were older than `max_age_ms` when an engine got them |
| `arb_engine_mutations_total` | counter | `result` | Signal changes by the result of their publication: `acked`, `duplicate`, `dropped` or `failed`. The last two leave a gap in the history |
| `arb_signal_projection_delay_seconds` | histogram |  | Time from the calculation of a signal until it is in Redis, where the API reads it |
| `arb_history_prune_failures_total` | counter |  | Failed attempts to delete old history |

## api

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `arb_api_streams_open` | gauge |  | Open WebSocket streams |
| `arb_api_streams_closed_total` | counter | `reason` | Streams that the server ended: `slow` (the client did not read), `revoked` (its access ended) or `unverifiable` (PostgreSQL could not confirm its access) |
| `arb_api_refused_total` | counter | `reason` | Requests that a [limit](limits.md#accounts-and-api) refused: `requests` (too many of one user, 429), `account_streams` (429), `all_streams` (503) or `password_checks` (too many at the same time, 503). The narrower limits, such as the one of logins, are not in it. The page counts twice for each refused stream, because it asks again over plain HTTP for the reason |

## notifier

Metrics marked with "leader" come from the leader only. If the leader cannot read a value, the metric is missing in that answer.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `arb_notifier_leader` | gauge |  | 1 while this process leads |
| `arb_notifier_oldest_due_age_seconds` | gauge |  | Leader: age of the oldest delivery that waits to be sent, 0 for none |
| `arb_notifier_sender_halted` | gauge |  | Leader: 1 while Telegram refuses the bot token |
| `arb_notifier_channel_rights_ok` | gauge |  | Leader with a bot token and a channel: 1 while the bot has its [rights in the channel](../operations/runbooks.md#telegram-the-bot-lost-its-rights-in-the-channel). The notifier checks them every minute |
| `arb_notifier_last_telegram_poll_timestamp_seconds` | gauge |  | Leader with a bot token: last successful answer to the poll for updates |
| `arb_notifier_deliveries_total` | counter | `state` | Deliveries by their end: `sent`, `failed`, `blocked`, `unknown`, `expired` or `revoked`. `blocked` is a failed delivery to a user who blocked the bot or deleted the chat; the delivery itself has the state `failed`. Many at once can mean that the notifier has the token of another bot (not tested). Those that ended as designed (`superseded`, `suppressed`) are not counted |
| `arb_notifier_delivery_delay_seconds` | histogram |  | Age of a message's content when Telegram accepted it. This is not how long the alert waited, because a waiting alert gets the newest numbers of its signal. For the wait see `arb_notifier_oldest_due_age_seconds` |

## What to watch

The [alert rules](../../deploy/monitoring/grafana/rules.yaml) watch the most important of these by themselves. The others help to find a cause:

| Question | Expression |
| --- | --- |
| Is a venue silent? | `time() - arb_market_last_record_timestamp_seconds` |
| Is the archive incomplete? | `increase(arb_archive_incomplete_seconds_total[10m]) > 0` |
| Has a partition no owner? | `max by (partition) (arb_partition_serving) == 0` |
| Has a partition two owners? | `sum by (partition) (arb_partition_serving) > 1`. During a handover this can be true for a moment |
| Are signals late? | `histogram_quantile(0.99, sum by (le) (rate(arb_signal_projection_delay_seconds_bucket[5m])))` |
| Is a consumer behind? | `arb_consumer_pending_messages > 100` |
| Were signal changes lost? | `increase(arb_engine_mutations_total{result=~"dropped\|failed"}[10m]) > 0` |
| Do requests fail? | `sum by (route) (rate(arb_http_request_duration_seconds_count{code=~"5.."}[5m]))` |
| Which store is away? | `arb_readiness_check_up == 0` |
| Is a connection pool too small? | `rate(arb_db_pool_wait_seconds_total[5m])` |
| Does nobody send alerts? | `sum(arb_notifier_leader) == 0`, `arb_notifier_sender_halted == 1` |
| Has the bot its rights in the channel? | `arb_notifier_channel_rights_ok == 0` |
| Do alerts wait? | `arb_notifier_oldest_due_age_seconds` |
| Do alerts fail? | `increase(arb_notifier_deliveries_total{state=~"failed\|unknown\|expired"}[10m])` |
| Did a process restart? | `changes(process_start_time_seconds[15m]) > 0` |

A process that is down shows nothing at all. For this the store records `up` for each address that it asks: 1 for an answer, 0 for none. When a container is gone, its address and its `up` disappear too, so the rule "Service down" names every service. It fires when an address does not answer, or when fewer processes answer than `arb_expected_processes` says.

`probe_success` comes from blackbox_exporter. It is 1 when a request to `/v1/signals` with an API key brought the status 200 and a complete snapshot.

## Profiles

A Go profile shows where a process spends CPU time and memory. It is off by default. Set [`PPROF_ADDR`](configuration.md#every-service) to a loopback address, for example `127.0.0.1:6060`, and restart the service. It logs `profiling is on`.

Only programs in the same network namespace can reach this address:

- For a process on this machine: `go tool pprof http://127.0.0.1:6060/debug/pprof/profile?seconds=10`.
- On Kubernetes: `kubectl port-forward` to port 6060 of the pod, then the same command. The chart has no value for the variable; `kubectl set env` adds it to a deployment until the next upgrade.
- In Compose: a container that joins the network of the service, `docker run --network container:<name>`.

A memory profile or a trace can contain data of the process. Treat the files as secret, and switch profiling off again afterwards.
