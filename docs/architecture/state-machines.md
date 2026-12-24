# State machines

## Order book

One book per market, in `market-data`. The venue decides how updates are numbered; the states are the same.

```mermaid
stateDiagram-v2
    [*] --> syncing: connection opened
    syncing --> ready: snapshot, and updates that continue it
    ready --> ready: next update in order
    ready --> invalid: gap, reset or interruption
    syncing --> invalid: snapshot too old or buffer full
    invalid --> syncing: new connection, or new snapshot (Binance)
    invalid --> ready: new snapshot (Bybit, OKX, Bitget)
```

- **syncing**: no usable book yet. For Binance, updates that arrive before the snapshot are buffered, at most 1024. The book is ready when the first update that follows the snapshot was applied. The other venues are ready with the snapshot.
- **ready**: every update continued the one before.
- **invalid**: continuity is lost. The sides are empty and no update is applied until there is a new snapshot.

On the wire a book is either `ready` or `invalid`; a syncing book is `invalid` with reason `syncing`.

Age is not a state of the book. A ready book that stops changing stays `ready`, and the engine refuses it once it is older than `max_age_ms`.

## Signal episode

One episode per asset, venue pair, direction, preset and size.

```mermaid
stateDiagram-v2
    [*] --> active: profitable and both books fresh, revision 1
    active --> active: new calculation, next revision
    active --> withdrawn: no_opportunity
    active --> withdrawn: stale_book or invalid_book
    active --> withdrawn: market_unavailable, new owner took over
    active --> expired: expires_at_ms passed, no withdrawal arrived
    withdrawn --> [*]: final
    expired --> [*]: final
```

- A withdrawn episode never comes back. If the route becomes profitable again, a new episode starts.
- The engine withdraws a signal soon after its books went stale. `expired` is what a reader concludes alone when that message does not arrive, for example because the engine died. It is not stored as a state.
- `stale_book` also covers two books whose times are too far apart. An engine that falls behind can cause this for a moment by itself. The same opportunity then continues as a new episode, see [engine input](arbitrage-engine.md#engine-input).
- `market_unavailable` is written by the consumers when they see a marker with a higher epoch. The engine itself does not send it.

## Delivery

One alert for one rule, in the table `notify_deliveries`.

```mermaid
stateDiagram-v2
    [*] --> pending: threshold reached
    pending --> sending: claimed
    retry_wait --> sending: claimed again
    sending --> sent: Telegram returned a message ID
    sending --> retry_wait: not sent, or asked to wait
    sending --> pending: sender halted, attempt returned
    sending --> unknown: outcome not known
    sending --> failed: Telegram refused
    sending --> expired: validity ran out before the call
    pending --> closed: may no longer be sent
    retry_wait --> closed: may no longer be sent
    state "closed without sending" as closed
```

"Closed without sending" stands for five final states:

| State | Reason |
| --- | --- |
| `superseded` | The signal ended, the value fell below the re-arm level, or the rule was changed, disabled or deleted |
| `revoked` | The user lost the grant, was disabled or unlinked Telegram, or the channel cannot be used |
| `suppressed` | The same rule alerted on the same route within `min_interval_s` |
| `expired` | Too little validity is left |
| `failed` | Five attempts were used |

`sent`, `unknown` and `failed` are final too. The complete table of events is in the [notifier decision](../decisions/notifier.md#delivery-state-machine).

## Channel membership

Access of one user to the private Telegram channel, in the table `channel_memberships`.

```mermaid
stateDiagram-v2
    [*] --> link_requested: user asks in the workspace
    link_requested --> link_issued: personal link created, valid 24 h
    link_requested --> removing: access ended, or no link within 24 h
    link_issued --> member: Telegram confirms the join
    link_issued --> removing: access ended, or link expired unused
    member --> removing: access ended
    removing --> removed: Telegram confirms the account is gone
    removing --> revoke_failed: Telegram refused
    revoke_failed --> removed: retry worked
    revoke_failed --> revoke_failed: retry failed
    removed --> [*]: deleted after 7 days
```

"Access ended" means: the `channel` grant was removed, the user was disabled, or the Telegram account was unlinked or replaced. A user who only blocked the bot stays a member.

`revoke_failed` is retried after 5 seconds, then at growing intervals up to 5 minutes, while the bot has its rights in the channel. The admin sees it in the workspace.

## Partition ownership

One row in `partition_assignments`, as one engine process sees it. The row of the consumer role follows the same states.

```mermaid
stateDiagram-v2
    [*] --> not_held: process started
    not_held --> held: claimed or adopted, epoch raised
    held --> serving: ownership confirmed, marker stored
    held --> held: marker not stored, retry at next poll
    held --> not_held: lost for the same reasons as when serving
    serving --> not_held: row names another owner, session or epoch
    serving --> not_held: 60 s without PostgreSQL
    serving --> not_held: shutdown, row released
    state "not held" as not_held
```

- *Claim* takes a row of the own instance name even from an older process. It happens only in the first successful round after the start, or when the process takes back its own row.
- *Adopt* takes a row that no session holds, for example after a handover.
- The 60 seconds are the default of `OWNERSHIP_GRACE`.
- The consumer role has an extra condition for *serving*: the previous holder must have stopped.
