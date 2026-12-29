# Runbooks

Each entry names a failure, how to check it, what to do and how to see that it is over. Only failures that the code handles or that a recorded test produced are listed.

**Not every action has been carried out as written.** Try these on a test system first:

| Action | What it rests on |
| --- | --- |
| Moving `__consumers__` to another engine by hand | The code. Tests cover the move of an asset, and the takeover by a new process of the same engine |
| `partitionctl bump` | The code and a database test, not a running system |
| The actions under [The engine does not keep up](#the-engine-does-not-keep-up) | The code. Only the symptom was measured |
| The Telegram entries | Tests against a double of Telegram and one recorded live run, not these steps in this order |

Commands are for the [local Compose stack](../guides/operator.md#start-a-local-stack): `arb` is the alias defined there. **With the monitoring, use the [longer alias](../guides/operator.md#monitoring) with three files for every command.** The short one does not know `grafana` and `blackbox`, and `up` with it starts VictoriaMetrics without the collection. `partitionctl` runs in a container on its network. On Kubernetes, `kubectl get pods` takes the place of `arb ps`, and `kubectl logs` and `kubectl exec` with `deployment/<service>` or `statefulset/<store>` that of `arb logs` and `arb exec`.

### Commands for NATS

`nats` is the [NATS command-line tool](https://github.com/nats-io/natscli), which is not part of the stack. Build it once, then give it the key of the operator:

```sh
CGO_ENABLED=0 GOBIN="$PWD/build" go install github.com/nats-io/natscli/nats@v0.5.2
nats() {
    docker run --rm --network arbanalytics_default \
        --volume "$PWD/build/nats:/nats:ro" --volume "$ARB_LOCAL_ENV_DIR/nats-operator.seed:/seed:ro" alpine:3.25.0 \
        /nats --server nats://nats:4222 --nkey /seed --inbox-prefix _INBOX.operator "$@"
}
nats consumer ls SIGNALS
```

On Kubernetes, forward the port with `kubectl port-forward pod/nats-0 4222` and run `build/nats` directly, with `--server nats://127.0.0.1:4222` and the path of the key.

The operator may look at the stream and its consumers, delete a consumer and empty the stream. For everything else the answer is `Permissions Violation`. A command that deletes asks first; without a terminal, as here, add `-f`.

## Alerts

What the [monitoring](../guides/operator.md#monitoring) sends, and where to read on:

| Alert | It means | Look at |
| --- | --- | --- |
| Service down | A process of a service is gone or stuck for 2 minutes | [Service down](#service-down) |
| Service not ready | A check of a service fails for 2 minutes | [A service is not ready](#a-service-is-not-ready) |
| Clocks differ | The clocks of two processes differ by over 0.5 seconds for 2 minutes | [Clocks differ](#clocks-differ) |
| API probe failed | A client with a key gets no correct signals | [API probe failed](#api-probe-failed) |
| API errors | More than 5 % of the requests fail for 10 minutes | [API errors](#api-errors) |
| Venue silent | A market got no record for over a minute | [Venue silent](#venue-silent) |
| Partition without exactly one owner | Nobody, or more than one engine, calculates an asset | [An engine is dead](#an-engine-is-dead) |
| Signals late | 1 % of the books of one engine wait for over a second | [The engine does not keep up](#the-engine-does-not-keep-up) |
| Signals lost | Changes could not be published | [Signals lost](#signals-lost) |
| NATS refuses a service | A service has no right to what it sends or reads, or its key is unknown | [NATS refuses a service](#nats-refuses-a-service) |
| Consumer backlog | More than 100 messages wait for 5 minutes | [Consumer backlog](#consumer-backlog) |
| Archive incomplete | The archive has a new hole | [Archive or metrics are not written](#archive-or-metrics-are-not-written) |
| Old data not deleted | Deleting failed three times in an hour | [Old data is not deleted](#old-data-is-not-deleted) |
| No notifier leads | Nobody sends messages to users | [No notifier leads](#no-notifier-leads) |
| Telegram does not answer | No answer for over 5 minutes | [Telegram does not answer](#telegram-does-not-answer) |
| Messages do not arrive | Messages to users failed for 10 minutes, and none arrived | [Messages do not arrive](#messages-do-not-arrive) |
| Channel rights lost | The bot cannot work in the Telegram channel | [Bot rights](#telegram-the-bot-lost-its-rights-in-the-channel) |
| DatasourceNoData, DatasourceError | A rule cannot see | [An alert rule cannot see](#an-alert-rule-cannot-see) |

One cause often raises several alerts. Begin with "Service down" and "Service not ready".

## Where to start

| You see | Look at |
| --- | --- |
| A service is not ready | [Which store is away?](#a-service-is-not-ready) |
| A service ends right after its start | [Start fails](#a-service-ends-at-start) |
| No signals at all | [No signals](#no-signals) |
| No signals for some assets | [An engine is dead](#an-engine-is-dead) |
| Signals are current, history is old | [Consumer backlog](#consumer-backlog) |
| Signals are old or vanish at once | [Consumer backlog](#consumer-backlog) |
| Signals change rarely, or end and return at once | [The engine does not keep up](#the-engine-does-not-keep-up) |
| No Telegram alerts | [No alerts](#telegram-no-alerts-arrive) |
| Replay says `exact: false` | [Replay is not exact](#replay-is-not-exact) |

## A service is not ready

**Symptom.** `/ready` answers 503. `/health` still answers 200, so the process is alive.

**Check.** Compare the services. The smoke test stops each store and records this pattern:

| Store away | Not ready |
| --- | --- |
| PostgreSQL | Engine, API, notifier |
| Redis | Engine, API |
| NATS | All services with a NATS connection, and the API in the Compose stack |
| None, but [NATS refuses to let it listen](#nats-refuses-a-service) | Engine or notifier |
| S3, VictoriaMetrics | None. Look at the [archive](#archive-or-metrics-are-not-written) |

The service itself also says it: [`arb_readiness_check_up`](../reference/metrics.md#every-service) at `/metrics` is 0 for each check that failed.

**Action.** Repair the store. Do not restart the services: they reconnect by themselves.

**Recovered when** `arb ps` shows every service `healthy` again.

What happens meanwhile:

- **PostgreSQL away.** The API refuses every request that needs a login, because it cannot check access. The engine continues for the [ownership grace period](../reference/limits.md#ownership-of-partitions) and then stops calculating. It logs `ownership poll failed`, later `row released` with the reason `ownership grace expired`, and `partition acquired` after the return. History continues from where it stopped, if the stream still holds the messages.
- **Redis away.** No current signals. The engine logs `projection store unavailable; retrying`. After a restart Redis is empty: the log shows `projection epoch created` and the engines send all open signals again.
- **NATS away.** Order books do not reach the engine, so open signals are withdrawn or expire. Changes that could not be published are lost. The engine logs `signal publication lost; history gap opened`, and history marks the interval as incomplete. After the return the consumers go on within a few seconds.
- **NATS back without its volume.** The engine that reads the stream ends after about a minute with `no heartbeat received`, and its new start creates the stream again. Kubernetes starts it by itself; in Compose run `arb up -d`. The notifier tries again until the stream exists.

## Service down

**Symptom.** Fewer processes of a service answer at `/metrics` than should run. That may be one of several, or all. For `api-probe` the probe itself is away, not the API.

**Check.** `arb ps -a` shows whether the containers run, and `arb logs <service>` their last lines. If all run and answer, the setting [`EXPECTED_PROCESSES`](../reference/configuration.md#every-service) is too high. On Kubernetes the chart sets it, so the alert also fires after `kubectl scale` to a lower number, and for a pod that no node has room for (`Pending`).

**Action.** If it has ended, see [A service ends at start](#a-service-ends-at-start), then `arb start <service>`. If it runs but answers nothing, not even `/health`, restart it.

**Recovered when** `arb ps` shows it `healthy`. The alert ends about a minute later.

## Clocks differ

**Symptom.** The clocks of two processes are more than 0.5 seconds apart. Signals are shown for too long, or vanish too early, see [Freshness](../architecture/quality.md#freshness). All processes on one machine have the same clock, so on a single machine only the last case below is possible.

**Check.** The panel "Clock of each process" on the dashboard "Overview" shows one line for each process. The one away from the others is wrong, and its address is in the legend. On Kubernetes `kubectl get pods -o wide` names the node of an address. On that machine:

```sh
timedatectl          # "System clock synchronized" must be "yes"
chronyc tracking     # with chrony: "System time" is the distance to its source
```

**Action.** Repair the time synchronization of the machine: the service must run and reach its server. Do not restart the services: they read the clock of the machine.

**If all machines are fine,** the clock of the one with VictoriaMetrics was set forward or back by 0.5 to 1.5 seconds, and a service restarted later. For addresses that VictoriaMetrics asked before the jump it goes on with the old time, for new ones it takes the right one, so they seem to differ. Restart VictoriaMetrics. After a larger jump it corrects itself at the next collection.

**Recovered when** the lines meet again. The alert ends about a minute later.

## API probe failed

**Symptom.** Every 30 seconds a probe asks for `/v1/signals` with an API key. The answer was not 200, was not a complete snapshot, or took more than 5 seconds.

**Check.** Ask the probe for its last attempts. The key is not shown:

```sh
arb exec blackbox wget -qO- 'http://127.0.0.1:9115/probe?module=signals&target=http://api:8080/v1/signals&debug=true'
```

| Status in the answer | Meaning | Action |
| --- | --- | --- |
| 401 | The key is missing, revoked or its owner was disabled | [Create a new key](../guides/operator.md#monitoring) |
| 503 | The API cannot check access or has no signals | [A service is not ready](#a-service-is-not-ready) |
| 200, but the check of the body fails | The API answers something else than a snapshot | Compare its version with the one that `deploy/monitoring/blackbox.yaml` belongs to |
| None | The API is away or too slow | [Service down](#service-down) |

**Recovered when** the same command shows `probe_success 1`.

## API errors

**Symptom.** More than 5 % of the requests end with a status of 500 or above.

**Check.** The dashboard Overview shows the status codes. Almost always a store is away: the log of the API names it, and "Service not ready" has fired too. If not, look at the panel "Requests refused by a limit":

| Reason | Meaning | Action |
| --- | --- | --- |
| `all_streams` | 200 streams are open in one API process, see "Open API streams" | Start another API process. More streams in one process need a [new measurement](capacity.md#streams-of-one-api-process) first |
| `password_checks` | Many logins at the same time; the log says "password checks are saturated" | Look for a client that tries passwords. Otherwise wait, it ends with the rush |

`requests` and `account_streams` are answered with 429 and do not cause this alert.

**Action.** Repair the store, see [A service is not ready](#a-service-is-not-ready), or act as the table says.

**Recovered when** the share is below 5 % again.

## A service ends at start

**Symptom.** The container is `Exited (1)`. The last log line is `service failed` with the reason.

| Error contains | Action |
| --- | --- |
| `nats: no servers available for connection` | Start NATS first, then the service |
| `nats: Authorization Violation` or `NATS_NKEY_SEED` | [NATS refuses a service](#nats-refuses-a-service) |
| `failed to connect to` with a database user | Start PostgreSQL. If the text says `password authentication failed`, the credentials directory does not belong to this volume |
| `redis must run without persistence and with noeviction` | [Redis stores or evicts data](#redis-stores-or-evicts-data) |
| `remove it (nats consumer rm SIGNALS notifier)` | [Notifier: consumer settings differ](#notifier-consumer-settings-differ) |
| `topology:`, `feeds`, or the name of a variable | Correct the setting, see [Configuration](../reference/configuration.md) and [Files](../reference/files.md) |

**Recovered when** the log shows `listening` and `/ready` answers 200. The Compose stack does not restart a service by itself: use `arb start <service>`.

## Venue silent

**Symptom.** No record of a market arrives for over a minute. Its signals are already withdrawn, because old prices are never shown.

**Check.** Are all markets of the venue silent, or one? Is its `market-data` alive? The log of `market-data` shows whether the connection broke.

**Action.** Restart `market-data` if its process has ended or hangs. If the venue itself is away, wait: the feed continues by itself.

**Recovered when** the dashboard Overview shows an age of a few seconds. If a market was removed from the feeds file on purpose, the alert goes on for up to a day; silence it in Grafana.

## Signals lost

**Symptom.** `dropped` or `failed` in the log line `engine runtime` grows, and the log shows `signal publication lost; history gap opened`.

**Check.** Is NATS away, or was it? `failed` means that NATS did not confirm a message, `dropped` that too many waited.

**Action.** Repair NATS. The engine then sends its current state again, so the current signals are right by themselves.

**Recovered when** the counters stand still. The alert ends 10 minutes after the last loss. The gap in history stays and is marked there.

**A loss can go without an alert** when it happens in the first seconds of a process, before its counters were collected for the first time. Losses while VictoriaMetrics was away are counted when it is back; this was tested for outages of up to 8 minutes, and after a longer one they may not be. The log line above and the gap in history exist in any case. The same is true for "Archive incomplete".

## NATS refuses a service

**Symptom.** The log of the service shows `NATS refuses this service` with the reason. NATS drops what it refuses and keeps the connection, so a service that may not send stays ready. An engine or a notifier that may not listen becomes "not ready". With an unknown key a service ends at its start; one that already ran goes on trying and is not connected.

**Check.** `arb logs nats | grep -E 'Violation|authentication error'` names the subject and the public key. `nats-users.conf` in the credentials directory says to which user the key belongs.

| The reason says | Meaning | Action |
| --- | --- | --- |
| `Authorization Violation` | NATS does not know the key | Both must come from the same credentials directory. NATS takes new keys at a restart: `arb up -d --force-recreate --wait nats` |
| `Permissions Violation for Publish to` or `for Subscription to` | The rights are older than the program, or the service has the key of another | Use one version for NATS and the services, then `arb up -d --force-recreate --wait nats`: a plain `up` does not notice a changed file. Compare `nats-users.conf` with the key that the service gets |

**A refusal in the log of NATS that no service reports**, neither in its log nor in `arb_nats_refused_total`, comes from somebody else, and no alert tells you. A known key there means that somebody else uses it: [change the keys](../../deploy/compose/README.md#change-the-keys-of-nats) and find out how it got out.

`nats: nkeys not supported by the server`, at the start of a service or in its line `no connection to NATS`, means that NATS still runs without users, with the settings of an older version. Start it again from this one.

A service that may not listen subscribes again only when it reconnects. The new start of NATS does that.

**Recovered when** the log shows no new refusal and the services are ready. The alert looks at the last 5 minutes and also ends when nothing new was refused, so do not take its end as a repair. Books that were refused are not sent again; the next one replaces them.

## Old data is not deleted

**Symptom.** `market-data` cannot clean the archive, or the engine cannot delete old history. Nothing breaks at once, but the disk fills.

**Check.** The label `job` of the alert names the service, and its log the error.

**Action.** Repair S3 for `market-data`, PostgreSQL for `arbitrage-engine`. Look at the free space.

**Recovered when** the next cleaning works: after 5 minutes for the archive, 10 for history. The alert ends within an hour.

## An alert rule cannot see

**Symptom.** An alert with the name `DatasourceError` or `DatasourceNoData`. The label `rulename` is the rule that is blind. This does not say that anything else is wrong, only that nobody would notice.

**Check.** Is it every rule or one?

- **`DatasourceError`, all rules.** VictoriaMetrics does not answer: `arb ps victoriametrics`.
- **`DatasourceNoData`, all rules.** It answers but collects nothing. `arb exec victoriametrics wget -qO- http://127.0.0.1:8428/api/v1/targets` shows each address and the last error. If the list is empty, VictoriaMetrics was started without `deploy/compose/monitoring.yaml`: run `arb up -d` with the [longer alias](../guides/operator.md#monitoring).
- **`DatasourceNoData`, one rule.** The metric is missing, for example because the service has not run since the store is empty.

**Action.** Repair the store or the collection. In the first minutes after a new installation the alert is normal.

**Recovered when** the message says `resolved`.

**What is not noticed.** The alert needs a rule without any data. If only one of several series vanishes, for example the backlog of one consumer because the engine cannot read it, Grafana ends the alert of that series and sends `resolved`. So after such a message look at the dashboard, not only at the message.

## Migration refuses to run

**Symptom.** `arb_notifier role missing: run deploy/compose/provision-roles.sql as superuser before migrating`, or the same for `arb_api or arb_operator`.

**Action.** Run the role step, then the migration. The role step can be repeated safely. If it stops with `POSTGRES_API_PASSWORD is not set`, the credentials directory is older than migration 00009: follow [the upgrade steps](../../deploy/compose/README.md#upgrade-to-one-role-per-service-migration-00009).

```sh
docker compose run --rm --no-deps provision-roles
docker compose run --rm --no-deps migrate
```

**Recovered when** the output ends with `successfully migrated database to version`.

## Redis stores or evicts data

**Symptom.** The engine ends with `projection: redis must run without persistence and with noeviction: <setting> is …`.

**Why it is refused.** Redis holds only the current signals. If it came back with old content, or dropped some of it when memory is short, the API would show wrong signals.

**Check.**

```sh
arb exec redis redis-cli config get save appendonly maxmemory-policy
```

**Action.** Set `save ""`, `appendonly no` and `maxmemory-policy noeviction` in the configuration of the Redis server, restart Redis, then start the engine. A managed Redis must allow the command `CONFIG GET`, because the engine reads these settings.

**Recovered when** the engine stays up and logs `consumer role acquired`.

## No signals

**Check** in this order:

1. Is `market-data` ready? Without a feeds file it is ready but produces nothing.
2. `/v1/archive/status` of `market-data`: `published_states` grows for each market.
3. `arb_l2_ready` in VictoriaMetrics is 1. It is 0 while a venue is silent for longer than `max_age_ms`, and after a lost message until the book gets a new snapshot. The sample feeds contain gaps and pauses on purpose, so short drops are normal there.
4. `/v1/partitions` of each engine: every asset has a row with `started: true` on exactly one engine.
5. `rejected_records` in `/v1/archive/status` does not grow. If it does, the log line `record rejected` names the reason.

When a venue goes silent, its signals are withdrawn with the reason `stale_book` within `max_age_ms` plus 250 ms. This is correct behaviour: old prices are never shown as current.

**Action.** Restart `market-data` if its process has ended. For missing owners go to [An engine is dead](#an-engine-is-dead).

If all of this is in order, there may simply be no profitable price difference. The web page shows this as an empty list, not as an error.

## An engine is dead

**Symptom.** Signals of some assets vanish and none return. No other engine takes over by itself.

After you removed an asset, the alert "Partition without exactly one owner" fires for its partition for up to a day, because the rule still remembers it. Silence it in Grafana.

The alert waits for 3 minutes. An engine that loses the database stops after 60 seconds (`OWNERSHIP_GRACE`), so two owners for that short time, as after a normal handover, raise no alert. Only a longer double ownership does.

**Check.** `partitionctl list` still shows the dead engine as owner. Its `/health` does not answer.

**Action, preferred:** start the engine again with the same `ENGINE_INSTANCE`. It takes its rows back. If it had crashed or was killed and owned `__consumers__`, it updates current signals and history again only when the old process has been silent for about 70 seconds (with the default settings). After a longer outage there is no wait.

**Action, if it cannot return:** give each of its rows to a running engine with the same topology:

```sh
partitionctl handover synthetic_BTC engine-a engine-b
```

- The command refuses a target that sent no sign of life in the last 5 seconds. Use `-force` only if you are about to start that target; until then nobody calculates the asset.
- **Move `__consumers__` too** if the dead engine owned it. Without that row, neither the current signals nor history are updated for any asset. The new owner waits until the old one can no longer be reading, which is when it has been silent for about 70 seconds.
- Change the [partitions file](../reference/files.md#partitions-file) to match.

**Recovered when** `partitionctl list` shows the new owner with a session, and its log shows `partition acquired`, or `consumer role acquired` for `__consumers__`.

## A partition does not start

**Symptom.** An engine owns a row but does not serve it, and is not ready. `/v1/partitions` shows `started: false`, and the log repeats `partition start failed; retrying at the next poll`.

**Check.** The error in that log line. A name that is not in the topology means that the engine and the database have different topologies.

**Action.** Correct the cause; the engine retries every second. If the row stays stuck without an error, take it again under a new epoch:

```sh
partitionctl bump synthetic_BTC
```

If it fails with `partition_assignments_epoch_check`, the epoch is at its maximum. No program sets such a value by itself, so look for an intruder, then [repair the row](../../db/privileges.md#tables).

**Recovered when** the epoch in `partitionctl list` is higher and the log shows `partition acquired`.

## The partitions file differs from the database

**Symptom.** At start the engine logs `partitions file differs from the stored owner`. `file_differences` in `/v1/partitions` lists the rows.

**Why.** The file only fills missing rows. After a handover the database is right and the file is old.

**Action.** Change the file to match `partitionctl list`. If the file is right, use `partitionctl handover`.

**Recovered when** `file_differences` is empty after the next start of the engine.

## Consumer backlog

**Symptom.** The engine logs `consumer backlog` with `history_pending` or `projection_pending` above 100. With a projection backlog, signals reach users late or expire before they are shown. For alerts, `consumer_pending` on `/status` of the notifier grows.

**Check.** Does the number fall from line to line? Then a short interruption is being worked off. If it grows, more signal changes arrive than can be stored.

**Action.**

1. Look at PostgreSQL first: each history message is one transaction, so a slow disk limits it. The log line `event handling failed; retrying` points to an error instead of slowness.
2. Reduce the input: fewer assets, presets, sizes or updates in each second. [Capacity](capacity.md) shows the measured limits. [ADR 59](../adr/0059-accept-two-updates-per-second.md) names the accepted load, which the test machine does not hold reliably: history can fall behind there while signals still arrive in time.
3. Does the log show `consumer not reset after a reconnect` just after NATS was away? Then the consumer goes on by itself after at most 30 seconds, the notifier after 12. If the line comes at every reconnect, look for a [refused right](#nats-refuses-a-service).
4. Do not delete the stream or the consumers. The messages in them would be missing in history.

More engines do not help here: they share the calculation, but history and projection have one reader each.

**Recovered when** the log line is `consumers` again, with numbers near 0.

If messages leave the stream before they were read, the log shows `history stream gap` or `projection stream gap`. The gap is recorded, and the engines are asked to send the current state again. No action is needed for current signals; the lost history cannot be restored.

## The engine does not keep up

**Symptom.** In the log line `engine runtime`, `merged_books` grows fast. Signals are current but change less often. Some end with the reason `stale_book` and return at once as new ones, which can repeat an alert.

**Why.** The engine gets more book states than it can calculate. It skips waiting states for newer ones, so the prices stay current, but a very short opportunity, or a short pause in one, can be missed. The first invalid book that waits is never skipped.

The alert names the address of the engine. `arb exec victoriametrics wget -qO- http://127.0.0.1:8428/api/v1/targets` shows which container has it.

**Check.** Compare two lines, which are 30 seconds apart. A few merged states are normal. If `late_books` grows too, books arrive too old or wait too long in the engine: look at NATS, `market-data` and the CPU. Is there free CPU on the machine?

**Action.** One engine calculates everything one after the other, so it can use about one CPU core for this. If the machine still has free CPU, or another engine runs on another machine, give assets to that engine with [`partitionctl handover`](../guides/operator.md#move-an-asset-to-another-engine). Otherwise another engine does not help: reduce the input as for a [consumer backlog](#consumer-backlog). Look for a backlog as well: the two often come together, and another engine does not help against it.

**Recovered when** both counters stand almost still.

## Archive or metrics are not written

**Symptom.** `market-data` stays ready, but logs `archive interval incomplete` or `metric push failed`.

**Check.** `/v1/archive/status`: `failed`, `dropped` and `incomplete_ms` grow, `last_error` names the cause. For the market series, `arb_metric_pushes_failed_total` at `/metrics` grows.

**Action.** Repair S3 or VictoriaMetrics, or the credentials. Signals are not affected. `market-data` tries again with the next data.

**Recovered when** `last_success_ms` moves on and `failed` stands still. The lost interval remains lost: a replay inside it is not exact, and charts have a hole.

## Replay is not exact

**Symptom.** `l2-replay` prints `"exact": false` with a `reason`.

| Reason | Meaning | Action |
| --- | --- | --- |
| `retention` | The time is older than the archive | None |
| `archive_gap` | No data for this time: `market-data` was not running, or the segment is not written yet | Try a time at least a minute back |
| `missing_segment` | A segment was dropped or failed | See [above](#archive-or-metrics-are-not-written) |
| `corrupt_segment` | The content does not match its manifest | Check the object store |
| `unsupported_format` | Written by another version of the program | Use the `l2-replay` of that version |

`resume_at_ms`, when present, is the next time for which an exact answer exists.

## The API disconnects streams

**Symptom.** Clients lose the WebSocket and connect again.

| Close code or log line | Meaning | Action |
| --- | --- | --- |
| Code 4401 | Access ended: key revoked, logout, account disabled | None. Create a new key if needed |
| Code 1011 | The API could not check the access again in time, or could not write to the client | Check PostgreSQL and the network |
| Code 1008, `projection subscriber too slow; disconnecting` | The client does not read fast enough | Correct the client |
| `projection tail failed; resynchronizing` | Redis was interrupted | Check Redis |

**Recovered when** clients stay connected. After each reconnection they get a full snapshot, so nothing must be repaired by hand.

## All users hit the login limit together

**Symptom.** Logins answer 429 although each user tried only once or twice.

**Check.** The API sees the address of the proxy instead of the user. This happens when `API_TRUSTED_PROXIES` does not contain the proxy. The log line `malformed X-Forwarded-For hop from a trusted proxy` means that the proxy sends an unreadable header.

**Action.** Set `API_TRUSTED_PROXIES` to the network of the proxy only, and restart the API. Never enter a network from which users connect directly: they could then choose their address themselves.

**Recovered when** logins work again. The [limits](../reference/limits.md#accounts-and-api) are counted in memory and start new with the process.

## Telegram: no alerts arrive

**Check** `/status` of each notifier:

| Field | Meaning | Action |
| --- | --- | --- |
| `role` is `standby` on all | No leader | [No notifier leads](#no-notifier-leads) |
| `sender_state` is `disabled` | No bot token | Set `TELEGRAM_BOT_TOKEN_FILE`, restart |
| `sender_state` is `halted` | Telegram refused the token | [Token rejected](#telegram-the-bot-token-is-rejected) |
| `rights_ok` is `false` | Only the channel is affected | [Bot rights](#telegram-the-bot-lost-its-rights-in-the-channel) |
| `consumer_pending` grows | Signals are read too slowly | [Consumer backlog](#consumer-backlog) |
| `oldest_due_age_ms` grows | Messages wait, for example because Telegram limits the rate | Wait. Messages that are too old are dropped on purpose |

If all are in order, one user may be affected: they blocked the bot, lost the grant `bot`, or their rule does not match. Their page Telegram shows the state of the connection and of the last messages.

**Many users are `blocked` at once in the panel "Deliveries".** The notifier probably has the token of another bot, which these users never started. No alert fires for this. Install the right token; users whose connection is shown as blocked must connect again. This follows from the code and was not tested.

**A message with the state `unknown`** may or may not have arrived: the answer of Telegram was lost or unclear, or the notifier died while sending. It is never sent again, because the user could get it twice. No action is needed, but do not tell the user that it was delivered.

**The log shows `class=conflict`.** Another program uses the same bot token. Stop it. During a change of the leader this can appear once.

## No notifier leads

**Symptom.** No process has the `role` `leader`, or the log repeats `leader election failed; retrying`.

**Check.** The leader holds a lock in a PostgreSQL session. Is PostgreSQL reachable? Does the notifier connect directly? Behind a pooler in transaction mode the lock does not work.

**Action.** Repair the connection. When a leader dies, another process takes over by itself; in the recorded test with a frozen leader this took 7 seconds. `leader.lost` and `leader.acquired` in the log show the change.

**Recovered when** exactly one process is the leader and its `messages_committed` grows.

## Telegram does not answer

**Symptom.** The notifier asks Telegram for news all the time, also when there is nothing to send. It got no valid answer for over 5 minutes, so alerts to users do not arrive either.

**Check.** `sender_state` in `/status` of the notifier. `halted` means that the [token is rejected](#telegram-the-bot-token-is-rejected). `class=conflict` in the log means that another program uses the same bot. Otherwise the network to `api.telegram.org` is broken.

**Action.** Repair the network. The notifier goes on by itself. Messages that became too old meanwhile are dropped on purpose.

**Recovered when** `arb_notifier_last_telegram_poll_timestamp_seconds` moves again.

## Messages do not arrive

**Symptom.** For 10 minutes messages to users ended as `failed`, `unknown` or `expired`, and not one arrived. Telegram may still answer the poll for updates, so "Telegram does not answer" can be silent. Users who blocked the bot do not raise this alert. If some messages arrive and others do not, there is no alert either; the panel "Deliveries" shows it.

**Check.** The page Deliveries of an administrator shows the state and the last error of each message. An answer 429 means that Telegram limits the rate, an answer 400 that it refuses the message. For the channel, see [the rights of the bot](#telegram-the-bot-lost-its-rights-in-the-channel).

**Action.** Follow [no alerts arrive](#telegram-no-alerts-arrive). A limit of the rate ends by itself. Lost messages are not sent again.

**Recovered when** `sent` grows in the panel "Deliveries". If there is nothing to send, the alert ends 10 minutes after the last failure. So `resolved` does not prove that messages arrive again. A channel in which the bot lost its rights has [an alert of its own](#telegram-the-bot-lost-its-rights-in-the-channel).

## Notifier: consumer settings differ

**Symptom.** The notifier logs an error that ends with `remove it (nats consumer rm SIGNALS notifier) and the notifier recreates it`. This happens after `CONSUMER_ACK_WAIT` was changed.

**Action.** Set the old value again. If the new value is wanted, stop all notifiers, run the command from the message [as the operator](#commands-for-nats), and start them.

**Recovered when** `/status` shows a leader and a number in `consumer_pending`. The position is also stored in PostgreSQL, so signals that were already handled are not sent again.

## Telegram: the bot token is rejected

**Symptom.** The log shows `telegram sender halted`, and `sender_state` is `halted`. Messages wait and expire.

**Action.**

1. Get a valid token from BotFather. If the old one may be known to others, revoke it there.
2. Write it to the token file and restart the notifier. The file is read at start only.

The notifier asks Telegram again every 30 seconds. If the same token is accepted again, it continues without a restart.

**Recovered when** `sender_state` is `running`.

## Telegram: the bot lost its rights in the channel

**Symptom.** The alert "Channel rights lost". In `/status` of the notifier `rights_ok` is `false`, and the page Admin, Channel shows the reason. Channel messages are not sent, and members cannot be added or removed. Private messages continue.

| Reason | Action |
| --- | --- |
| `no channel configured` | Enter the channel ID |
| `the configured chat is not a channel` | Correct the ID |
| `public channel: membership cannot be controlled` | Make the channel private |
| `the bot needs administrator rights to post messages, invite users and restrict members` | Give the bot **all three** rights. The web version of Telegram may switch off the right to ban when it saves; use the app |

**Recovered when** `rights_ok` is `true`, at most about a minute later. The alert ends about a minute after that. It also ends while PostgreSQL is away or no notifier leads, so look at `rights_ok`. Failed removals are then repeated by themselves.

## Telegram: change the channel

The channel cannot be changed while it has members, because the bot would lose track of them. The API answers 409.

1. Remove the grant `channel` from every member.
2. Wait until the member list on the page Admin, Channel shows only "Removed".
3. Prepare the new private channel with the bot as administrator, and enter its ID.
4. Wait for `rights_ok`, then grant `channel` again. The users ask for new links.

**If a member stays at "Removal failed, being retried"** (state `revoke_failed`), give the bot its rights in the old channel back. If the old channel no longer exists, only a person with access to the database can release the change, after making sure that nobody can still read the channel. [Channel change](../decisions/notifier.md#channel-change) describes this case.

## Go back to an older version

Written steps exist for five borders. The automatic check covers only the way back over the migrations from 7 on, not a complete procedure. For other versions, read the migrations between the two versions first.

- [Before SeaweedFS 4.59 and VictoriaMetrics v1.159.0](../../deploy/compose/README.md#upgrade-seaweedfs-or-victoriametrics): the series need the backup from before the upgrade. Restore it before you start anything of the older release, also when you follow one of the entries below, because `market-data` starts the older stores too.
- [Before the users of NATS](../../deploy/compose/README.md#upgrade-to-one-nats-user-per-service): the keys. Go back with NATS and all services together.
- [Before one role per service](../../deploy/compose/README.md#upgrade-to-one-role-per-service-migration-00009): the API and the engine shared a login.
- [Before stage 8](../decisions/partitions.md#rollback-to-a-release-before-stage-8): ownership of partitions.
- [Before stage 10](../decisions/notifier.md#rollback): the notifier. Remove the channel members first, otherwise they keep their access.

## Planned

These procedures do not exist yet. Do not improvise them on a system whose data matters.

| Procedure | Issue |
| --- | --- |
| Backup and restore of PostgreSQL | #47. The [recovery targets](targets.md#recovery) are set |
