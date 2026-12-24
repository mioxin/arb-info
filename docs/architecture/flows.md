# Main flows

Each section shows one flow in its normal course and then what happens when a step fails. Words such as *epoch* and *projection* are explained in the [overview](overview.md#terms).

## Exchange update to browser

```mermaid
sequenceDiagram
    participant F as Feed
    participant M as market-data
    participant N as NATS
    participant E as arbitrage-engine
    participant R as Redis
    participant A as api
    participant B as Browser

    F->>M: raw update
    M->>M: apply to the book
    M->>N: complete book (NATS Core)
    N->>E: book
    E->>E: price all sizes, both directions
    E->>N: signal.upsert.v1 (JetStream)
    N->>E: same event to the projection consumer
    E->>R: apply, next cursor of the view
    E->>N: acknowledge
    R->>A: change log entry
    A->>B: stream.change.v1
    B->>B: check cursor, show until expiry
```

The projection consumer runs in the engine that holds the consumer role. With one engine that is the same process that calculated the signal.

- A lost book is replaced by the next complete one.
- A lost signal event leaves a hole in the stream numbers. The consumer notices it and asks the engines to publish their state again.
- If the browser misses a change, the cursor shows it and the page starts from a new snapshot.
- Whatever fails, a signal is not shown after `expires_at_ms`.

## Engine start

```mermaid
sequenceDiagram
    participant E as arbitrage-engine
    participant P as PostgreSQL
    participant N as NATS

    E->>P: add missing partition rows
    E->>P: heartbeat with a new session
    E->>P: claim own rows, epoch raised
    P-->>E: rows and epochs
    loop each partition
        E->>P: do I still own it at this epoch?
        P-->>E: yes
        E->>N: epoch marker signal.epoch.v1
        N-->>E: stored
        E->>E: start calculating with empty books
    end
    N->>E: every book within about a second
    E->>N: signals with the new epoch
```

The marker must be stored before the first signal is sent. It closes the open signals of the earlier epoch, because nobody can say whether they are still true. If the marker cannot be stored, the partition stays stopped and the next poll, a second later, tries again.

## Partition handover

An operator moves a partition between two running engines.

```mermaid
sequenceDiagram
    participant O as Operator
    participant P as PostgreSQL
    participant A as Engine A
    participant B as Engine B
    participant N as JetStream
    participant C as Consumers

    O->>P: partitionctl handover: owner B, epoch raised
    A->>P: poll
    P-->>A: row no longer names me
    A->>A: stop this partition
    B->>P: poll and adopt the free row
    P-->>B: granted with a new epoch
    B->>N: epoch marker
    N->>C: marker
    C->>C: close A's open signals
    B->>N: signals with the new epoch
    A-->>N: a late signal with the old epoch
    N->>C: late signal
    C->>C: drop and count it
```

Both engines poll once per second. For a moment both or neither may calculate. That is harmless: consumers accept only the epoch of the last marker. `partitionctl` refuses a target without a heartbeat in the last 5 seconds unless `-force` is given.

Moving the consumer role works the same way with one more rule. The new holder starts to read only when the old one has reported that it stopped, or has been silent long enough that it must have stopped.

## History

```mermaid
sequenceDiagram
    participant N as JetStream
    participant H as History consumer
    participant P as PostgreSQL
    participant A as api
    participant C as Client

    N->>H: event with stream number
    H->>P: begin, lock the stored position
    H->>P: check number and epoch
    H->>P: update the episode
    opt first, last or material change
        H->>P: store the event
    end
    H->>P: save position, commit
    H->>N: acknowledge
    C->>A: GET /v1/history
    A->>P: page of stored events
    P-->>A: rows, newest first
    A-->>C: changes and next token
```

- If the process dies between commit and acknowledgement, the event comes again. Its number equals the stored position, so it changes nothing.
- If numbers are missing, a row in `signal_history_gaps` records how many, and the engines are asked for a refresh.
- Which changes are material is described in [arbitrage-engine](arbitrage-engine.md#consumers), how long they are kept in [limits](../reference/limits.md#retention).

## Signal to Telegram

```mermaid
sequenceDiagram
    participant N as JetStream
    participant C as notifier consumer
    participant P as PostgreSQL
    participant S as notifier sender
    participant T as Telegram

    N->>C: signal.upsert.v1
    C->>C: match cached rules
    C->>P: rule state, delivery "pending", position
    C->>N: acknowledge
    C->>S: wake
    S->>P: read due deliveries
    S->>S: wait for the rate limit
    S->>P: claim, checking rule, grant, binding, validity
    P-->>S: delivery is "sending"
    S->>T: sendMessage
    T-->>S: message ID
    S->>P: "sent" with message ID
```

- If the signal ends before the claim, the delivery becomes `superseded` and nothing is sent.
- If the connection breaks after the request was written, the delivery becomes `unknown` and is not repeated.
- If the rule was changed or the grant removed, the claim finds no row.

## Registration and login

```mermaid
sequenceDiagram
    participant Ad as Admin
    participant U as New user
    participant A as api
    participant P as PostgreSQL

    Ad->>A: create invitation with role and grants
    A->>P: store its hash
    A-->>Ad: invitation, shown once
    Ad->>U: hands over the invitation
    U->>A: register with invitation, name, password
    A->>A: hash the password (Argon2id)
    A->>P: consume invitation, create user and grants
    A-->>U: 201, no session yet
    U->>A: login
    A->>P: read the password hash
    A->>A: compare
    A->>P: store the session hash
    A-->>U: session cookie, 12 hours
```

The very first invitation comes from the operator: `accessctl invite -role admin`. Consuming the invitation and creating the user are one transaction, so an invitation cannot serve two people.

An unknown name costs the same hashing time as a wrong password. After ten failed logins for one name and address, one more attempt is allowed every 90 seconds.

## Key revocation

```mermaid
sequenceDiagram
    participant C as API client
    participant A as api replica 1
    participant P as PostgreSQL
    participant B as api replica 2
    participant U as Key owner

    C->>A: open stream with key
    A->>P: check key and grant
    A-->>C: snapshot, then changes
    U->>B: DELETE /v1/keys/{id}
    B->>P: mark the key revoked
    B-->>U: 204
    loop every second
        A->>P: are the open streams still allowed?
    end
    P-->>A: this key is not
    A-->>C: close 4401
```

A new request with the key fails at once, because each request is checked in PostgreSQL. Open streams normally close within about 2 seconds on every replica; the upper limit is in [limits](../reference/limits.md#accounts-and-api). The same applies when the `api` grant is removed, the user is disabled or a session ends.

If PostgreSQL cannot be asked, the replica closes the streams with `1011` after about 3 seconds instead of trusting an old answer.

## Archive and replay

```mermaid
sequenceDiagram
    participant L as Market loop
    participant W as Archive writer
    participant S as S3
    participant R as l2-replay
    participant O as Operator

    L->>W: raw lines of one minute
    W->>S: segment with starting checkpoint
    W->>S: manifest with checksum
    O->>R: market and time
    R->>S: find the manifest that covers the time
    R->>S: read the segment
    R->>R: verify checksum, restore checkpoint, apply lines
    R-->>O: book, or the reason why not
```

The replay uses the same reducer as the live service. The answer says whether the book is exact. If it is not, it names a reason: `retention`, `missing_segment`, `corrupt_segment`, `unsupported_format` or `archive_gap`, and where possible the next time at which an exact book exists.
