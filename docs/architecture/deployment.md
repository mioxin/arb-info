# Deployment

This page describes what can be deployed today: one Docker Compose setup for one machine, for development and acceptance checks. There is no production deployment. What a production one needs is listed [below](#what-is-missing).

## Compose setup

`compose.yaml` holds the stores and the broker. `deploy/compose/apps.yaml` adds the services. The commands are in [the Compose guide](../../deploy/compose/README.md).

```mermaid
flowchart TB
    host["Host<br/>127.0.0.1, random ports"]
    subgraph net["Compose network"]
        frontend["frontend"]
        api["api"]
        engine["arbitrage-engine"]
        md["market-data"]
        notifier["notifier"]
        pg["postgres<br/>volume"]
        nats["nats<br/>volume"]
        redis["redis<br/>memory only"]
        vm["victoriametrics<br/>volume"]
        s3["s3, SeaweedFS<br/>volume"]
    end

    host -->|"HTTP"| frontend
    host -->|"HTTP"| api
    host -->|"health, status"| engine
    host -->|"health, status"| md
    host -->|"health, status"| notifier
    md -->|"books"| nats
    md -->|"series"| vm
    md -->|"segments"| s3
    engine -->|"books in, signals out"| nats
    engine -->|"projection"| redis
    engine -->|"history, ownership"| pg
    api -->|"mirror"| redis
    api -->|"accounts, history"| pg
    notifier -->|"signals"| nats
    notifier -->|"deliveries"| pg
```

The stores have no port on the host.

### Order of the start

```mermaid
flowchart LR
    pg["postgres healthy"]
    roles["provision-roles<br/>runs once"]
    migrate["migrate<br/>runs once"]
    broker["nats and redis healthy"]
    engine["arbitrage-engine ready"]
    api["api"]
    notifier["notifier"]
    stores["nats, victoriametrics,<br/>s3 healthy"]
    md["market-data"]

    pg -->|"database accepts logins"| roles
    roles -->|"roles exist"| migrate
    migrate -->|"tables exist"| engine
    broker -->|"reachable"| engine
    engine -->|"projection exists"| api
    migrate -->|"tables exist"| notifier
    broker -->|"nats reachable"| notifier
    stores -->|"reachable"| md
```

Each label is the condition that the next step waits for.

The API waits for the engine because it is not ready before a projection exists.

### Images

| Image | Contents |
| --- | --- |
| Services | `FROM scratch` with one static binary, user 65532, port 8080. The binary is built before the image ([build](../build.md)) |
| `frontend` | Alpine with `busybox httpd` and the built files, same user and port |
| NATS | Built from `deploy/nats` |
| Other stores | Published images with fixed versions |

A service image has no shell. Its health check is the binary itself: `/service ready`.

### Configuration and secrets

`deploy/compose/init-credentials.sh` creates random passwords in a private directory outside the checkout and prints its path. Each container gets only the file it needs. The PostgreSQL superuser password reaches only the database and the step that creates the roles. The demo feeds and topology files are mounted read-only.

## Start and stop of a service

| Step | Behaviour |
| --- | --- |
| Start | Settings are read and checked. A wrong value ends the process with an error |
| Running | `/health` answers 200. `/ready` answers 200 only if all probes pass within one second |
| `SIGTERM` | `/ready` turns to 503. Open HTTP requests get 5 seconds to finish. Then the background work ends, for example sending the last signals and releasing partitions. **It has no overall time limit** |
| Kill | Compose kills a process 7 seconds after `SIGTERM`. A process killed before it has finished releases nothing |

Compose defines no restart policy. A process that ends stays down until someone starts it.

## Several replicas

| Service | More than one | Condition |
| --- | --- | --- |
| `api` | Yes | Rate limits count per replica |
| `arbitrage-engine` | Yes | Each has its own `ENGINE_INSTANCE` and a common partitions file |
| `market-data` | Yes | Each market in one feeds file only |
| `notifier` | Yes | One works, the others wait |

The Compose setup starts one of each. The acceptance checks run several ([coverage](../decisions/partitions.md), [access](../decisions/access.md)).

## What is missing

| Missing | Consequence today | Plan |
| --- | --- | --- |
| Ingress with TLS that joins the page and the API | The page of the Compose setup cannot reach the API. `make qa-channels` puts Traefik in front for its tests | [Web decision](../decisions/web.md#production-ingress-stage-11) |
| Kubernetes deployment | None | Helm charts (#88), [ADR 0064](../adr/0064-helm-charts.md) |
| Backup of PostgreSQL | Data is lost with the volume | #47, [targets](../operations/targets.md#recovery) |
| NATS logins per service | Everyone on the network may publish | #90 |
| Database role per service | Engine and API share a role | #65, #72, [ADR 0063](../adr/0063-direct-postgresql-with-roles.md) |
| Real market data | Synthetic feeds only | [Market admission](../market-admission.md). Real prices by snapshots are planned (#96), [ADR 0061](../adr/0061-real-prices-by-snapshots.md) |
