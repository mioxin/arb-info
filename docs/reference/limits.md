# Ports, limits and retention

These values are fixed in the code unless a variable is named. Measured throughput is in [Capacity](../operations/capacity.md), the goals are in [Targets](../operations/targets.md).

## Ports

| Port | Program | Use |
| --- | --- | --- |
| 8080 | All four services | HTTP. Change it with `HTTP_ADDR` |
| 8080 | Web page image | Static files |
| 5432 | PostgreSQL | Database |
| 6379 | Redis | Current signals |
| 4222 | NATS | Messages |
| 8222 | NATS | Monitoring and health |
| 8428 | VictoriaMetrics | Metrics, write and read |
| 8333 | SeaweedFS | S3 |

In the local Compose stack only the services and the web page are reachable from the host, each on a random port of `127.0.0.1`. `docker compose port <service> 8080` shows it. The acceptance runs take free ports from 20000 to 29999, `make qa-slice` one from 18000 to 18999.

What each service answers:

| Path | Services | May be public |
| --- | --- | --- |
| `/health`, `/ready` | All | No need |
| `/v1/…` | `api` | Yes, this is the [API](../contracts/v1/README.md) |
| [`/metrics`](metrics.md) | All | **No.** It has no login |
| `/v1/partitions` | `arbitrage-engine` | **No.** It has no login |
| `/v1/archive/status` | `market-data` | **No.** It has no login |
| `/status` | `notifier` | **No.** It has no login |

## Retention

How long data is kept:

| Data | Store | Kept for |
| --- | --- | --- |
| Detailed signal history | PostgreSQL | 7 days. After an update from a version that kept 30 days, the engine deletes what is older |
| Archive of order books | S3 | 24 hours, plus at most about 7 minutes until the next cleaning |
| Market series and metrics of the services | VictoriaMetrics | 30 days, set by `-retentionPeriod` in `compose.yaml` |
| Signal messages | NATS stream `SIGNALS` | 1 hour, at most 1 GiB, then the oldest are dropped |
| Current signals | Redis | Until they expire. Lost at each restart, on purpose |
| Alert deliveries and gap records of the notifier | PostgreSQL | 30 days |
| State of closed rule crossings | PostgreSQL | 24 hours |
| Removed channel members | PostgreSQL | 7 days |
| Heartbeats of stopped engines | PostgreSQL | 1 day |

There is no backup yet (planned, #47).

## Calculation

| Limit | Value |
| --- | --- |
| Age of a book state | `max_age_ms` in the topology file, 2 s in the samples |
| Time between the two books | `max_leg_difference_ms`, 0.5 s in the samples |
| Check for expired signals | Every 250 ms |
| Engine input | One slot per market with at most two waiting states: the latest and, calculated before it, the first invalid one. A newer state replaces the waiting latest one, which the log counts as `merged_books`. States that are older than `max_age_ms` when the engine gets them give no signal and count as `late_books` |
| Engine output | Queue of 1024 signals. When it is full or NATS is away, signals are lost and the loss is recorded as a gap in history |
| Unchanged book published again | Every second, `BOOK_REANNOUNCE` |

Which signal changes history keeps:

- the first revision of each episode and every withdrawal;
- a change between full and partial fill;
- a revision whose net profit differs by at least 10 % from the last stored one, or has the other sign;
- at least one revision every 5 seconds.

## Archive

| Limit | Value |
| --- | --- |
| Segment | 60 s, `ARCHIVE_SEGMENT_SECONDS`, at most 16 MiB before compression |
| One record | 1 MiB |
| Segments that wait for upload | 4 per market. When they are full, the segment that has just closed is lost, and its time is recorded as incomplete |
| Time for one upload, with all its attempts | Three quarters of a segment: 45 s with the default length |
| Cleaning | Every 5 minutes |

## Ownership of partitions

| Limit | Value |
| --- | --- |
| Heartbeat and check of ownership | Every second |
| Time without the database before an engine stops | 60 s, `OWNERSHIP_GRACE` |
| Age of the target's heartbeat that `partitionctl handover` accepts | 5 s |
| Messages in work per consumer | 1. This keeps the order exact |
| Attempts per message | Until it succeeds. A message that can never succeed is dropped and logged as `event terminated` |

## Accounts and API

| Limit | Value | Answer when exceeded |
| --- | --- | --- |
| Requests with a login | 100, then 10 per second, per user. Web sessions and API keys count apart | 429 |
| Logins and registrations | 5 per minute and client, `API_RATE_AUTH_PER_MINUTE`. IPv6 clients are counted by their /64 network | 429 |
| Failed logins | 10 per username and client, then one every 90 s | 429 |
| New API keys | 10, then one every 6 s, per user | 429 |
| Active API keys | 10 per user | 409 |
| Open streams | 5 per account | 429 |
| Open streams of all users | 200 per API process, [calculated](../operations/capacity.md#streams-of-one-api-process), not measured in the full system | 503 |
| New Telegram links | 5, then one every 2 minutes, per user | 429 |
| Changes of rules, channel requests | 10, then one every 6 s, per user | 429 |
| Rules | 20 per user | 409 |
| Rows of history and of delivery lists | 50 by default, at most 100 per page | 400 |
| Request body | 16 KiB | 400 |
| Password | 12 to 128 bytes | 400 |
| Username | 3 to 32 characters: letters from a to z (stored in lower case), digits, `.`, `_`, `-` | 400 |
| Password checks at the same time | 2 per API process, others wait up to 2 s | 503 |

Rates and streams are counted by each API process on its own. Two processes allow twice as much. A restart starts from zero.

Not counted as requests: `GET /v1/clock`, `GET /v1/me`, `GET /v1/keys`, `GET /v1/telegram/binding`, an admin's lists of users and invitations, logout, and every action that takes access away. A user without requests left can therefore still revoke keys, unlink Telegram and log out, and an admin can still disable an account. The reason and the cost are in [ADR 0067](../adr/0067-request-and-stream-limits.md).

Known gaps:

- A user cannot end another session of their own. A stolen session works until it expires or an admin disables the account, which is final. Until then it can also use up the requests of the owner's page.
- A refused request still costs the query that checks its session or key, because the user is known only then. The limit protects what comes after it.
- `GET /v1/history` and the delivery lists share 4 database connections, and one query may take up to 5 s. One user with 4 slow queries at once can make the others wait that long.
- An admin's lists of users and invitations return every row and are not limited. With many accounts they need pages.
- Requests without a valid session or key have no limit of their own, except logins and registrations.

| Lifetime | Value |
| --- | --- |
| Web session | 12 hours |
| Invitation | 24 hours by default with `accessctl`, at most 7 days |
| Telegram account link | 10 minutes, one use |
| Channel join link | 24 hours |
| End of an open stream after access was withdrawn | At most 5 s. Access is checked every second |

## Alerts and Telegram

| Limit | Value |
| --- | --- |
| Shortest time between alerts of one rule for the same route (asset, buying venue, selling venue) | 60 s to 24 hours, 10 minutes by default |
| Messages | 25 per second in total, 1 per second to one person, 1 per 3 s to the channel |
| Attempts per alert | 5, with pauses from 1 s to 30 s |
| Time for one send | 10 s |
| Rule change becomes effective | Within 2 s |
| Removal from the channel | Checked every second. A failed removal is tried again after 5 s, later up to every 5 minutes |
| Check of the bot's token and channel rights | Every minute; every 30 s while sending is stopped |
| Takeover by a standby notifier | It tries every 2 s |

## Processes

| Limit | Value |
| --- | --- |
| Readiness checks | 1 s for all together |
| Stop after SIGTERM | Open HTTP requests get 5 s. The background work then ends by itself, **without an overall limit**. The Compose files allow 7 s before they kill. A process that is killed earlier may not release its work |
| Database connections of one API process | At most 13: 8 for requests, 1 for the check of streams, 4 for history and delivery lists |
| Database connections of one notifier | At most 4, plus 1 for the leader lock |
