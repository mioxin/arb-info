# notifier

Compares each signal change with the users' alert rules, sends Telegram messages and controls who is in the private Telegram channel.

| | |
| --- | --- |
| Inputs | JetStream stream `SIGNALS` (durable consumer `notifier`), rules and bindings in PostgreSQL, Telegram updates |
| Outputs | Telegram messages and channel membership calls, delivery and membership rows in PostgreSQL |
| State | PostgreSQL. In memory only the rule cache, rate limits and retry delays |
| HTTP | `/health`, `/ready`, `GET /status`, `GET /metrics` |
| Settings | [Configuration](../reference/configuration.md#notifier) |

`/status` and `/metrics` have no authentication. Keep them off the public ingress.

## One leader

Several processes may run, one works. The leader holds a PostgreSQL advisory lock on its own connection and proves every second that the connection lives. The others try every two seconds. If the last proof is older than 2.5 seconds, the leader pauses its work. A frozen leader loses the lock after 5 seconds without activity, because PostgreSQL ends its session.

## Parts of the leader

```mermaid
flowchart TB
    js["JetStream<br/>SIGNALS"]
    consumer["Consumer"]
    cache["Rule cache<br/>reloaded every 2 s"]
    pg["PostgreSQL<br/>outbox and state"]
    outbox["Outbox sweep<br/>every 250 ms"]
    sender["Sender<br/>4 to 8 workers"]
    poller["Update poller"]
    reconciler["Membership reconciler<br/>every second"]
    tg["Telegram Bot API"]

    js -->|"one signal change"| consumer
    cache -->|"matching rules"| consumer
    pg -->|"eligible rules"| cache
    consumer -->|"position, rule state, delivery"| pg
    outbox -->|"closes what cannot be sent"| pg
    pg -->|"due deliveries"| sender
    sender -->|"message"| tg
    sender -->|"outcome"| pg
    tg -->|"/start, join requests, joins"| poller
    poller -->|"binding, membership"| pg
    pg -->|"members to add or remove"| reconciler
    reconciler -->|"links, removals"| tg
```

**Consumer.** One transaction per message covers the stream position, the epoch check, the state of each rule and the new deliveries. After a crash the message comes again and changes nothing twice.

**Rules.** A rule watches one view and compares the engine's own `net_profit_quote` or `return_on_purchase_cost_pct` with a threshold. It fires when the value reaches the threshold and can fire again after the value fell below `rearm_below`. Two alerts of one rule for the same route are at least `min_interval_s` apart, 600 seconds by default. The full rules are in the [contract](../contracts/v1/README.md#notifier).

**Outbox.** A delivery is a row before it is a message. While it waits, later revisions of the signal refresh its text and its validity. The sweep closes deliveries that may no longer be sent. The states are in [state machines](state-machines.md#delivery).

**Sender.** It checks the rule, grant, binding and validity again in the statement that claims the row. It then sends once. When it cannot know whether Telegram received the message, the delivery ends as `unknown` and is not sent again: a missed alert is preferred to a repeated one.

It keeps to 25 messages per second in total, one per second for a private chat and one per 3 seconds for the channel.

**Membership.** A user links a Telegram account through a one-time link and asks for access in the web workspace. The notifier creates a personal invite link, approves the join request only for that account, and removes the account when the grant or the link ends.

## Without a bot token

The token is read from the file `TELEGRAM_BOT_TOKEN_FILE`. Without it the notifier still evaluates rules and writes deliveries, but nothing is sent and the deliveries expire. The sender state is then `disabled`. The shipped Compose setup runs this way.

## Failure behaviour

| Failure | What happens |
| --- | --- |
| Leader lost or frozen | A standby takes over, normally within about 7 seconds |
| PostgreSQL lost | The leader steps down and tries again. `/ready` answers 503 |
| NATS refuses to let it listen | `/ready` answers 503 until it connects again. See [the runbook](../operations/runbooks.md#nats-refuses-a-service) |
| NATS lost | Waiting deliveries are still sent while valid. The consumer continues at its stored position |
| Messages missing from the stream | A row in `notify_stream_gaps` and a refresh request to the engines |
| Token refused (`401`, `404`) | The sender halts. Deliveries stay `pending` and expire. A check every 30 seconds resumes it once the token works |
| Telegram asks to wait (`429`) | That chat pauses. Three such answers in 10 seconds pause all chats |
| User blocked the bot (`403`) | The delivery fails and the binding becomes `blocked` until the user sends `/start` again |
| Bot loses its channel rights | Channel deliveries end as `revoked`. Removals wait as `revoke_failed` |

## Main packages

| Package | Purpose |
| --- | --- |
| `internal/notify` | Leader election, consumer, outbox, sender, membership |
| `internal/notify/rules` | Threshold logic without any I/O |
| `internal/notify/telegram` | Bot API client, error classes, update polling |
| `internal/notify/telegramtest` | Telegram double for tests |
| `internal/signals/fenced` | Position and epoch check, shared with history |

The API side of rules and bindings is `internal/notify/notifyapi`, which runs in [api](api.md). Related: [notifier decision](../decisions/notifier.md), [ADR 0044](../adr/0044-notifier-single-leader.md), [ADR 0045](../adr/0045-delivery-outbox.md).
