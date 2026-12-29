# Quality attributes

What the system promises, how it keeps the promise, and where the promise ends. Measured numbers are in [capacity](../operations/capacity.md), goals in [targets](../operations/targets.md).

## Freshness

**A signal is never shown as current after `expires_at_ms`.**

- The expiry is the exchange time of the older book plus `max_age_ms`. Delays on the way do not extend it.
- The engine withdraws stale signals. The API filters expired ones from its answers. The page hides them by the server's clock.
- So the promise does not depend on a withdrawal arriving.

Limits: it relies on synchronized clocks between `market-data`, engines and API replicas. A program that uses the API must check the expiry itself.

## Order

| Where | What holds |
| --- | --- |
| One market | Updates are applied to the book in the order of the venue's numbers. A gap makes the book invalid. The engine sees the books in order but may skip some |
| One partition | One goroutine calculates, so revisions of an episode grow by one |
| Stream to consumer | One message in work at a time, retries included, so nothing overtakes |
| One view, API to client | Cursors have no gaps. A gap means that the client must start from a snapshot |
| Between partitions or views | No order is promised |

## What is guaranteed on failure

| Data | Guarantee | How |
| --- | --- | --- |
| Books | At most once | The next complete book replaces a lost one |
| Signal events, engine to stream | At most once | The publisher drops the oldest rather than block. The loss is recorded as a time interval |
| Stream to history and notifier | Effect exactly once per message | Position and effect are in one PostgreSQL transaction |
| Stream to projection | Effect exactly once per message | One Lua script with the position |
| Messages lost in the stream | Noticed, not repaired | Numbers are missing. A gap row is written and the engines publish their current state |
| Telegram messages | At most once per delivery when the outcome is unclear | `unknown` is not repeated. After a clear refusal to accept it is tried again, up to five times |
| Archive | Complete, or marked as incomplete | Manifest and incomplete intervals |

The current picture recovers after each of these failures. History can have holes, and says where.

## Only one owner counts

Two engines may calculate the same partition for a moment, for example after a network failure. Consumers accept only signals with the epoch of the last marker, so the older engine has no effect. The notifier has the same protection through its lock and the check of its age before each step.

The remaining risk is small and known: a notifier that freezes in the middle of a Telegram request can finish it after another has taken over. The other does not repeat that delivery, because the row is already `sending`.

## Availability

| Lost | Still works | Stops |
| --- | --- | --- |
| `market-data` | Accounts, history, rules | Signals run out within `max_age_ms` |
| `arbitrage-engine` | Accounts, history reads, rules | Signals run out. No other engine takes over by itself |
| `api` | Calculation, history, alerts | All access. Another replica continues |
| `notifier` | Everything else | Alerts, unless a standby runs |
| NATS | Accounts, history reads | Signals and new alerts |
| Redis | History, alerts | Current signals and the stream |
| PostgreSQL | Calculation for the grace period | Logins, all API requests that need an account, history, alerts |
| S3 or VictoriaMetrics | Everything users see | Archive or market series |

Each store runs as a single instance.

`/ready` of a service turns to 503 when one of its probes fails, even if part of its work continues.

## Overload

Whatever waits between two steps has a limit, so memory stays bounded. When a step cannot keep up:

- the engine skips books that a newer one has replaced ([engine input](arbitrage-engine.md#engine-input)), so signals are updated less often but stay current;
- the publisher loses the oldest events and records it;
- the API disconnects the slow client;
- the archive loses a segment and records it.

History and the notifier can fall behind the stream under load. Current signals do not wait for them.

Which load is accepted, and why, is in [ADR 0059](../adr/0059-accept-two-updates-per-second.md). The measurements do not show that the test machine holds this load reliably; see [capacity](../operations/capacity.md#result).

## Exact numbers

Money and quantities are decimal strings on the wire and exact decimals in the code. No calculation uses floating point. The notifier and the page never recalculate a result of the engine ([ADR 0021](../adr/0021-exact-decimal-arithmetic.md)).

## Security boundaries

```mermaid
flowchart LR
    internet["Internet"]
    ingress["Ingress with TLS<br/>planned"]
    subgraph inside["Private network"]
        web["frontend"]
        api["api"]
        md["market-data"]
        engine["arbitrage-engine"]
        notifier["notifier"]
        stores["PostgreSQL, Redis,<br/>NATS, S3, metrics"]
    end
    tg["Telegram"]

    internet -->|"HTTPS"| ingress
    ingress -->|"static files"| web
    ingress -->|"/v1 only"| api
    api -->|"role arb_api"| stores
    engine -->|"role arb_app"| stores
    notifier -->|"role arb_notifier"| stores
    md -->|"S3 key"| stores
    notifier -->|"HTTPS with bot token"| tg
```

| Boundary | Protection |
| --- | --- |
| Client to API | Each request is checked in PostgreSQL. If the check is impossible, the answer is no |
| Browser | `HttpOnly`, `Secure`, `SameSite=Strict` cookie. Requests from other origins that change something are refused |
| API key | Limited by scope and by the owner's grant. Cannot manage keys, sessions or Telegram |
| Secrets in the database | Only hashes of passwords, sessions, keys and one-time tokens |
| Bot token | Only the notifier has it, from a file. It is removed from error texts |
| Telegram identity | One-time link created in a logged-in session. The bot accepts it only in a private chat |
| Database | Every service has [its own role](../../db/privileges.md) with only the rights it needs. None can change the schema. The engine cannot read accounts |
| NATS | Every service has [its own user](data.md#who-may-do-what-in-nats) with only the rights it needs. Nobody gets in without a key |
| Log of access changes | Can only be added to |

Known gaps:

- The services have endpoints without a login: `/metrics` in all four, `/v1/partitions` in the engine, `/v1/archive/status` in `market-data` and `/status` in the notifier. They must not be public. `make qa-channels` and `make qa-k8s` check this for `/metrics` of the API.
- Redis and VictoriaMetrics accept everyone on the private network of Compose. On Kubernetes only the services that need them can connect.
- The traffic to NATS is not encrypted, and its monitoring port 8222 answers everyone who can connect to it. An engine or a notifier that was taken over could repeat old signals or fill the stream. The engine could also send forged books to other engines and change the settings of the stream, see [ADR 0065](../adr/0065-nats-user-per-service.md).
- SeaweedFS checks credentials only on the S3 port 8333. Its other ports are open to everyone on the private network: master 9333 and 19333, filer 8888 and 18888, volume server 9340 and 19340, S3 gRPC 18333. Without credentials the archive can be read, changed and deleted there. This gap is open in the Compose setup. On Kubernetes the [Helm charts](../../deploy/helm/README.md#who-may-connect) close these ports with a network policy, if the cluster enforces policies.
- VictoriaMetrics accepts everyone on the private network of Compose, also for writing. Someone there could hide an alert.
- In Compose nothing limits which connections a container opens, so a service that was taken over can send data to any address. On Kubernetes each pod reaches [only what it needs](../../deploy/helm/README.md#who-may-connect). Grafana may connect to every public IPv4 address, because its receiver of alerts can be any, see [ADR 0066](../adr/0066-outgoing-connections.md).
- An API key with the scope `settings` can read signal data in delivery texts.

## Testability

The engine and the reducers take time and input from outside and give the same output for the same input. Acceptance checks run the real programs with real stores and cause real failures ([ADR 0016](../adr/0016-qa-with-real-processes.md)).
