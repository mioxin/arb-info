# Web workspace

A React application that is built to static files. It shows the live signals and lets users manage rules, their Telegram link and API keys. Admins manage users and the channel in it.

| | |
| --- | --- |
| Inputs | The `/v1` API on its own origin |
| Outputs | API calls |
| State | In the page only. The session cookie is not readable by scripts |
| Server | `busybox httpd` on port 8080, static files only |

The page calls `/v1` on the address it was loaded from. Something in front must therefore serve the static files and the API under one HTTPS origin. The Compose setup contains no such proxy, see [deployment](deployment.md#what-is-missing).

## How it is built

```mermaid
flowchart LR
    pages["Pages<br/>src/pages"]
    query["TanStack Query<br/>src/api.ts"]
    stream["SignalStream<br/>src/stream.ts"]
    view["View rules<br/>src/view.ts"]
    clock["Server clock<br/>src/clock.ts"]
    api["api"]

    pages -->|"reads and changes"| query
    pages -->|"follows one view"| stream
    pages -->|"asks the time"| clock
    query -->|"REST"| api
    stream -->|"WebSocket"| api
    stream -->|"applies each frame"| view
    clock -->|"GET /v1/clock every 5 s"| api
```

| Address | Page |
| --- | --- |
| `#/register` | Registration with an invitation |
| `#/signals`, `#/signals/<episode>` | Live table. Alerts link to the second form |
| `#/history` | Stored changes |
| `#/rules`, `#/telegram`, `#/keys` | Alert rules, Telegram link and channel, API keys |
| `#/admin` | Users, invitations, shared rules, channel. Shown to admins; the API checks the role itself |

Addresses use the part after `#`. The static server needs no special rules, and an invitation in the address never reaches a server.

## Rules it follows

- **Values are shown as sent.** Amounts are decimal strings. The page sorts and filters them as exact numbers and never converts them to floating point.
- **Expiry follows the server's clock.** The page asks for the server time every 5 seconds and lets rows disappear when they expire, even without a connection.
- **Gaps are not repaired.** Each change must carry the next number of its view. Otherwise the page reconnects and starts from a new snapshot.
- **A dead connection is noticed.** Some connections end without a signal. After three unanswered time requests and 10 seconds without a frame the page reconnects. That takes at most 20 seconds.
- **Reconnects are spread out.** The wait is random and grows up to 30 seconds.
- **Changes are sent once.** Reads are retried, changes are not.
- **Close code `4401` means access ended.** The page returns to the login form.

## Failure behaviour

| Failure | What the user sees |
| --- | --- |
| Connection lost | "Connection lost. Reconnecting". The last rows stay until they expire |
| API answers 503 | A message and, for reads, up to three retries |
| Session ended | The login form. The address is kept, so an alert's link still works after the login |

Related: [web decision](../decisions/web.md), [ADR 0013](../adr/0013-static-react-frontend.md), [ADR 0053](../adr/0053-web-workspace.md), [ADR 0054](../adr/0054-browser-stream-liveness.md).
