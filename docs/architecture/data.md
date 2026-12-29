# Data

Where each piece of data lives, who writes it and who reads it. How long it is kept is in [limits](../reference/limits.md#retention).

| Store | Holds | If it is lost |
| --- | --- | --- |
| NATS Core | Books and refresh requests in transit | Nothing to restore: the next book replaces the last |
| NATS JetStream | The signal events of the last hour | Consumers record a gap and ask for a refresh |
| Redis | Current signals | Rebuilt from the engines within seconds |
| PostgreSQL | Accounts, rules, deliveries, history, ownership | **Must be restored from a backup.** Backups are planned (#47) |
| VictoriaMetrics | Market series, metrics of the services | Lost, no service depends on it. Alerts are blind meanwhile |
| S3 | Raw order book updates | Lost, replay is not possible for that time |

## NATS subjects

`<partition>` is the asset ID in which every character other than letters, digits, `_` and `-` is replaced by `_`: `synthetic:BTC` becomes `synthetic_BTC`.

| Subject | Transport | Written by | Read by | Content |
| --- | --- | --- | --- | --- |
| `book.state.v1.<partition>` | Core | `market-data` | `arbitrage-engine` | Complete book |
| `signal.upsert.v1.<partition>` | JetStream | `arbitrage-engine` | Consumers | New or changed signal |
| `signal.withdraw.v1.<partition>` | JetStream | `arbitrage-engine` | Consumers | End of a signal |
| `signal.epoch.v1.<partition>` | JetStream | `arbitrage-engine` | Consumers | Epoch marker |
| `engine.refresh.v1` | Core | Consumers | `arbitrage-engine` | Request to publish everything again. At most one per 2 seconds and process |

The JetStream subjects belong to one stream, `SIGNALS`, stored on disk with one replica.

| Durable consumer | Runs in | Writes to |
| --- | --- | --- |
| `history` | `arbitrage-engine` with the consumer role | PostgreSQL |
| `projection` | `arbitrage-engine` with the consumer role | Redis |
| `notifier` | Leading `notifier` | PostgreSQL |

All three confirm each message explicitly and have at most one message in work, which keeps the order exact. The payloads are defined in the [contract](../contracts/v1/README.md#wire-formats).

### After a reconnect to NATS

When NATS stops, a message or its confirmation can get lost on the way. The server then counts the message as delivered and sends nothing else until the confirmation is overdue: 30 seconds for `history` and `projection`, 12 for `notifier`. So a consumer that gets no message right after a reconnect resets itself, and the server sends every message that was not confirmed again. Only the process that reads the consumer does this, and only while it has no message in work. A message can come twice in this way; the handlers recognise it by its position in the stream. If the reset fails, it is logged and tried again until the server would send the message by itself.

This needs a reconnect. If a connection falls silent without being closed, for example because a machine disappears from the network, the reset does not help:

- The engine that reads the consumers misses the heartbeat of the server after 30 seconds and ends with an error. Its new start connects again.
- All other connections, those of the notifier, of `market-data` and of an engine that only calculates, connect again when two pings of the client stayed without an answer. It sends one every 2 minutes, so this takes 4 to 6 minutes.

### Who may do what in NATS

Each service logs in with a key of its own. NATS refuses everything that is not in this table, and nobody gets in without a key. The rights are in [deploy/nats/nats.conf](../../deploy/nats/nats.conf), the reasons in [ADR 0065](../adr/0065-nats-user-per-service.md).

| User | May send | May receive |
| --- | --- | --- |
| `market-data` | Books | Nothing |
| `engine` | Signals and refresh requests. Create and change the stream `SIGNALS`; create, read, confirm and reset its consumers `history` and `projection` | Books, refresh requests |
| `notifier` | Refresh requests. Create, read, confirm and reset the consumer `notifier` | Only answers |
| `operator` | Look at the stream and the consumers, delete a consumer, empty the stream. For a person, see the [runbooks](../operations/runbooks.md) | Only answers |

The API has no user. The notifier may ask for a refresh because it notices a gap in the stream like the other two consumers. A service hears only the answers to its own requests: they arrive under `_INBOX.<user>.`.

All engines share one user, and so do all `market-data` processes.

Two limits: the engine and the notifier can have stored signals and answers of JetStream sent to any subject. So a notifier that was taken over can repeat old signals, and an engine can send anything, also forged books to other engines. The engine can also change the settings of the stream. The [ADR](../adr/0065-nats-user-per-service.md#consequences) says why this is accepted.

## Redis keys

The projection writer in the engine writes, the API reads. All keys carry the tag `{sig}`, so they would stay together in a cluster.

| Key | Type | Content |
| --- | --- | --- |
| `{sig}:epoch` | string | Random name of this projection. A new one means that everything before is void |
| `{sig}:gseq` | string | Number of the last change over all views |
| `{sig}:seq` | string | Position in `SIGNALS` |
| `{sig}:active` | hash | Episode to signal |
| `{sig}:view` | hash | Episode to view |
| `{sig}:expiry` | sorted set | Episode by expiry time |
| `{sig}:cursors` | hash | View to number of its last change |
| `{sig}:log` | stream | About the last 10,000 changes, for the API mirrors |
| `{sig}:pepoch` | hash | Partition to ownership epoch |
| `{sig}:rev:<episode>` | string | Highest revision seen, kept for 2 hours |

Redis runs without persistence and with `noeviction`. A restored or partly evicted projection could show old signals as current. An empty one cannot.

## PostgreSQL

All tables are in the schema `arb` and are created by the files in `migrations/`. `market-data` does not use PostgreSQL.

Each service and `partitionctl` have their own database role, and PostgreSQL enforces who may read and write what:

| Role | Used by | May do |
| --- | --- | --- |
| `arb_migrate` | goose | Owns the schema |
| `arb_app` | `arbitrage-engine` | Signal history, and ownership of partitions without changing the owner |
| `arb_api` | `api`, `accessctl` | Accounts, access and alert rules, single columns of the notifier's tables, and read the signal history |
| `arb_notifier` | `notifier` | Its own tables, and what it reads for alerts |
| `arb_operator` | `partitionctl` | Move a partition, and add to the log of these moves |

Every table has one owning service. [db/privileges.md](../../db/privileges.md) lists the owner, the rights of every role and the reason for each exception; a test compares it with the database. The services connect directly, without a service in between ([ADR 0063](../adr/0063-direct-postgresql-with-roles.md)).

The diagrams leave out some columns. The migrations are the complete source.

### Signal history

Written by the engine's history consumer, read by the API.

```mermaid
erDiagram
    signal_episodes ||..o{ signal_events : "groups by episode_id"
    signal_partition_epochs ||..o{ signal_episodes : "fences by partition"
    signal_episodes {
        text episode_id PK
        text partition
        text preset_version
        text requested_quote
        bigint first_seen_ms
        bigint last_seen_ms
        bigint last_revision
        bigint expires_at_ms
        bigint withdrawn_at_ms
        text withdraw_reason
        bigint owner_epoch
    }
    signal_events {
        text episode_id PK
        bigint revision PK
        text event_type
        text partition
        bigint stream_seq
        jsonb payload
        timestamptz recorded_at
    }
    signal_partition_epochs {
        text partition PK
        bigint epoch
        bigint fenced_count
    }
    signal_history_gaps {
        bigserial id PK
        text kind
        bigint lost_count
        timestamptz detected_at
    }
    signal_consumer_offsets {
        text consumer PK
        bigint stream_seq
    }
```

Dotted lines are links by value without a foreign key. The last two tables stand alone: known losses, and the position in the stream.

### Partition ownership

Written by the engines and `partitionctl`.

```mermaid
erDiagram
    engine_sessions ||..o{ partition_assignments : "holds by session"
    partition_assignments ||..o{ partition_handovers : "is logged by partition"
    partition_assignments {
        text partition PK
        text owner
        text session
        text previous_session
        bigint epoch
    }
    engine_sessions {
        text session PK
        text instance
        timestamptz last_poll_at
        boolean pulling
    }
    partition_handovers {
        bigserial id PK
        text partition
        text action
        text from_owner
        text to_owner
        bigint epoch
        boolean forced
        text recorded_by
    }
```

Only `arb_operator` can add rows to `partition_handovers`. No role of a program can read, change or delete them. `recorded_by` is always the login role.

### Accounts and access

Written by the API and `accessctl`. The notifier may read three columns of `users` and all of `grants`, and may add rows about its own actions to `access_audit`, only through a database function.

```mermaid
erDiagram
    users |o--o{ invitations : "creates or uses"
    users ||--o{ grants : "holds"
    users ||--o{ sessions : "logs in with"
    users ||--o{ api_keys : "owns"
    users ||--o| user_settings : "saves"
    users {
        uuid user_id PK
        text username "unique"
        text password_hash
        text role
        timestamptz disabled_at
    }
    invitations {
        uuid invitation_id PK
        bytea token_hash "unique"
        text role
        text_array grants
        uuid created_by FK
        uuid consumed_by FK
        timestamptz expires_at
    }
    grants {
        uuid user_id PK "also FK"
        text scope PK
        uuid granted_by FK
    }
    sessions {
        uuid session_id PK
        bytea token_hash "unique"
        uuid user_id FK
        timestamptz expires_at
        timestamptz revoked_at
    }
    api_keys {
        uuid key_id PK
        uuid user_id FK
        bytea secret_hash "unique"
        text_array scopes
        timestamptz revoked_at
        timestamptz last_used_at
    }
    user_settings {
        uuid user_id PK "also FK"
        text preset_version
        text requested_quote
    }
    access_audit {
        bigint audit_id PK
        uuid actor_user_id
        text action
        text target
        jsonb detail
    }
```

`access_audit` is a log and stands alone, without foreign keys. Neither the API nor the notifier can change or delete its rows.

### Telegram identity and channel

```mermaid
erDiagram
    users ||--o{ telegram_binding_tokens : "requests link"
    users ||--o| telegram_bindings : "links account"
    users ||--o{ channel_memberships : "joins channel"
    users |o--o{ telegram_settings : "last changed channel"
    telegram_binding_tokens {
        bytea token_hash PK
        uuid user_id FK
        timestamptz expires_at
        timestamptz consumed_at
    }
    telegram_bindings {
        uuid user_id PK "also FK"
        bigint telegram_user_id
        bigint chat_id
        text state
    }
    channel_memberships {
        bigint membership_id PK
        uuid user_id FK
        bigint telegram_user_id
        text state
        text invite_link
        timestamptz link_expires_at
    }
    telegram_settings {
        smallint id PK
        bigint channel_chat_id
        uuid updated_by FK
        boolean rights_ok
        timestamptz rights_checked_at
        text sender_state
    }
```

| Table | `api` writes | `notifier` writes |
| --- | --- | --- |
| `telegram_binding_tokens` | Creates and deletes | Marks as used |
| `telegram_bindings` | State, to unlink | Everything |
| `channel_memberships` | Creates a request | Everything |
| `telegram_settings` (one row) | Which channel | Title, bot rights, sender state |

### Alert rules and deliveries

```mermaid
erDiagram
    users |o--o{ notify_rules : "owns personal rule"
    notify_rules ||--o{ notify_deliveries : "produces"
    users |o--o{ notify_deliveries : "receives"
    notify_rules ||..o{ notify_rule_state : "tracks per episode"
    notify_rules {
        uuid rule_id PK
        integer rule_version
        uuid owner_user_id FK
        text target
        text metric
        numeric threshold
        numeric rearm_below
        integer min_interval_s
        boolean enabled
        timestamptz deleted_at
    }
    notify_rule_state {
        text episode_id PK
        uuid rule_id PK
        bigint last_revision
        boolean above
        boolean closed
    }
    notify_deliveries {
        bigint delivery_id PK
        uuid rule_id FK
        text episode_id
        bigint arming_revision
        uuid user_id FK
        text state
        integer attempts
        bigint expires_at_ms
        bigint telegram_message_id
    }
    notify_consumer_offset {
        text consumer PK
        bigint stream_seq
    }
    notify_partition_epochs {
        text partition PK
        bigint epoch
    }
    notify_stream_gaps {
        bigint id PK
        bigint lost_count
    }
```

The API writes `notify_rules` and reads `notify_deliveries`. The notifier reads the rules and writes all other tables. A shared rule for the channel has no owner, and its deliveries have no user.

## VictoriaMetrics series

Pushed by `market-data` every second. No service reads them.

| Series | Labels | Meaning |
| --- | --- | --- |
| `arb_l2_ready` | `exchange`, `instrument` | 1 when the book is usable |
| `arb_l2_best_bid`, `arb_l2_best_ask` | same | Best prices |
| `arb_l2_spread_bps` | same | Spread in hundredths of a percent |
| `arb_l2_depth_bid_quote`, `arb_l2_depth_ask_quote` | same | Value of the best 10 levels |

These series exist for people and tools that query VictoriaMetrics. The metrics of the services themselves, also those of the archive, are at [`/metrics`](../reference/metrics.md) of each service. VictoriaMetrics collects them every 15 seconds.

## Object storage

Each market has a directory in the archive bucket. Slashes in the instrument become dashes.

```text
l2/<exchange>/<instrument>/<start ms>-<run>-<index>.ndjson.zst   raw records, compressed
l2/<exchange>/<instrument>/<start ms>-<run>-<index>.json         manifest
```

| Part | Meaning |
| --- | --- |
| Start | First moment of the segment in Unix milliseconds, 13 digits |
| Run | Random name of the process run |
| Index | Number of the segment in this run, 6 digits |
| First line of the segment | Format and the book at the start |
| Manifest | SHA-256, sizes, time ranges, known incomplete intervals |
