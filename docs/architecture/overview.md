# Architecture overview

ArbAnalytics compares spot order books of the same asset on several exchanges and reports when buying on one and selling on the other would leave a profit after fees. It only calculates and informs: it places no orders and holds no exchange credentials.

This page shows the system from the outside in: who uses it, which processes it consists of, and which code belongs to which process.

**Current state.** Only synthetic (generated) market data is admitted. `market-data` refuses any feed whose mode is not `synthetic`, and `internal/topology` describes what a deployment may compare. No exchange connection exists yet. [Market admission](../market-admission.md) lists what a live market needs.

## Terms

The words this section of the documentation uses most. The [glossary](../reference/glossary.md) has more.

| Term | Meaning |
| --- | --- |
| Order book, L2 | The bids and asks of one market, summed per price level |
| Venue | An exchange |
| Market | One instrument on one venue, for example BTC/USDT on `binance` |
| Preset | A named, versioned set of assumptions, mainly fees, with the trade sizes it offers |
| View | One preset with one trade size. A user looks at one view at a time |
| Signal | A profitable route found for one view: asset, venue to buy on, venue to sell on, amounts |
| Episode | The life of one signal, from the first profitable calculation to its withdrawal |
| Revision | The number of a change within an episode, starting at 1 |
| Partition | All calculations for one asset. One engine owns a partition at a time |
| Ownership epoch | A number that grows whenever the ownership of a partition is taken again. It tells old results from current ones |
| Projection | The set of current signals, kept in Redis |
| Durable consumer | A named reader whose position NATS JetStream remembers |

## System context

```mermaid
flowchart LR
    user["Member<br/>web browser"]
    admin["Admin<br/>web browser"]
    client["API client<br/>program with a key"]
    tguser["Telegram user"]
    operator["Operator<br/>shell"]
    sys["ArbAnalytics"]
    tg["Telegram Bot API"]
    feeds["Exchange market data<br/>synthetic today"]

    feeds -->|"order book updates"| sys
    user -->|"reads signals, sets alert rules"| sys
    admin -->|"invites users, grants access"| sys
    client -->|"REST and WebSocket"| sys
    operator -->|"first invitation, partition moves"| sys
    sys -->|"alerts, channel membership"| tg
    tg -->|"/start, join requests"| sys
    tg -->|"messages"| tguser
```

The two roles in the code are `admin` and `member`. What a member may use is decided by three grants: `api` (API keys), `bot` (personal Telegram alerts) and `channel` (the shared Telegram channel).

## Containers

A container here is a separately running process or store.

```mermaid
flowchart TB
    subgraph clients["Clients"]
        browser["Browser"]
        program["API client"]
    end
    subgraph services["Services"]
        frontend["frontend<br/>static files"]
        api["api"]
        engine["arbitrage-engine"]
        md["market-data"]
        notifier["notifier"]
    end
    subgraph stores["Stores and broker"]
        nats["NATS<br/>Core and JetStream"]
        redis["Redis<br/>current signals"]
        pg["PostgreSQL"]
        vm["VictoriaMetrics"]
        s3["S3 storage"]
    end
    tg["Telegram Bot API"]

    browser -->|"loads the page"| frontend
    browser -->|"REST, WebSocket"| api
    program -->|"REST, WebSocket"| api
    md -->|"book states"| nats
    md -->|"market series"| vm
    md -->|"raw updates"| s3
    nats -->|"book states, signal events"| engine
    engine -->|"signal events"| nats
    engine -->|"current signals"| redis
    engine -->|"history, ownership"| pg
    redis -->|"snapshot and changes"| api
    api -->|"accounts, rules, history reads"| pg
    nats -->|"signal events"| notifier
    notifier -->|"deliveries, membership"| pg
    notifier -->|"messages, membership calls"| tg
```

| Container | Role | Page |
| --- | --- | --- |
| `market-data` | Rebuilds order books, publishes them, archives the raw updates | [market-data](market-data.md) |
| `arbitrage-engine` | Calculates signals. Also writes history and the projection | [arbitrage-engine](arbitrage-engine.md) |
| `api` | Accounts, REST and WebSocket | [api](api.md) |
| `notifier` | Evaluates alert rules, sends Telegram messages, manages the channel | [notifier](notifier.md) |
| `frontend` | Static web workspace | [web](web.md) |
| NATS, Redis, PostgreSQL, VictoriaMetrics, S3 | See [data](data.md) | [data](data.md) |

The services do not call each other over HTTP. They meet in NATS, Redis and PostgreSQL. Why there are four of them is recorded in [ADR 0008](../adr/0008-go-and-four-services.md).

## Code layout

`cmd/` holds one directory per program and little logic. The logic is in `internal/`.

| Program | What it is |
| --- | --- |
| `cmd/market-data`, `cmd/arbitrage-engine`, `cmd/api`, `cmd/notifier` | The four services |
| `cmd/accessctl`, `cmd/partitionctl`, `cmd/l2-replay` | Operator tools: first invitation, partition ownership, archive replay |
| `cmd/telegram-fake`, `cmd/slice-stand`, `cmd/*-verify` | Test doubles and acceptance checks. They are not deployed |

| Directory | Contents |
| --- | --- |
| `migrations/` | PostgreSQL schema, applied by goose |
| `db/` | SQL queries. `make sqlc` generates Go code from them |
| `frontend/` | React workspace |
| `deploy/` | Compose overlay, demo feeds, topology and partitions files |
| `qa/` | Acceptance checks that run the real programs |
| `docs/contracts/v1/` | The API and event contract |

## Components

The main packages of the services and how they use each other. Generated query packages and minor dependencies are left out.

```mermaid
flowchart TB
    subgraph mdp["market-data"]
        marketdata["marketdata<br/>one loop per market"]
        adapters["book, marketdata/l2<br/>book rules per venue"]
        archive["archive"]
        metrics["marketmetrics"]
    end
    subgraph ep["arbitrage-engine"]
        lifecycleE["lifecycle.Engine<br/>wiring and supervisor"]
        host["enginehost"]
        eng["engine"]
        pricing["pricing"]
        partition["partition"]
        history["history"]
        projW["projection<br/>writer"]
    end
    subgraph ap["api"]
        lifecycleA["lifecycle.API<br/>wiring"]
        access["access"]
        apip["api"]
        notifyapi["notify/notifyapi"]
        projR["projection<br/>mirror"]
    end
    subgraph np["notifier"]
        notify["notify"]
        rules["notify/rules"]
        telegram["notify/telegram"]
    end
    fenced["signals, signals/fenced<br/>stream and consumer rules"]

    marketdata -->|"applies records"| adapters
    marketdata -->|"hands raw lines"| archive
    marketdata -->|"samples books"| metrics
    lifecycleE -->|"starts partitions"| host
    lifecycleE -->|"polls ownership"| partition
    lifecycleE -->|"runs consumer"| history
    lifecycleE -->|"runs consumer"| projW
    host -->|"feeds books"| eng
    eng -->|"prices a route"| pricing
    history -->|"transaction per message"| fenced
    projW -->|"decodes events"| fenced
    notify -->|"transaction per message"| fenced
    lifecycleA -->|"guards routes"| access
    lifecycleA -->|"serves signals"| apip
    lifecycleA -->|"serves rules, bindings"| notifyapi
    apip -->|"subscribes to a view"| projR
    notify -->|"evaluates"| rules
    notify -->|"sends"| telegram
```

`internal/service` is the shared shell of the four services: HTTP server, `/health`, `/ready`, shutdown. `internal/natsconn` logs in to NATS, waits while the server is not reachable yet, and counts what it refuses. `internal/topology` reads the topology file for the engine and the API.

## Where to read next

- [Main flows](flows.md): what happens step by step.
- [State machines](state-machines.md): the states of books, signals, deliveries, members and partitions.
- [Data](data.md): subjects, keys, tables, series and objects.
- [Deployment](deployment.md) and [quality attributes](quality.md).
- [Architecture decisions](../adr/README.md): why it is built this way.
