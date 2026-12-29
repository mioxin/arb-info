# Deployment

This page describes what can be deployed today: a Docker Compose setup for one machine, and Helm charts for Kubernetes. The charts are checked on a throwaway cluster only; there is no production deployment. What a production one needs is listed [below](#what-is-missing).

## Compose setup

`compose.yaml` holds the stores and the broker. `deploy/compose/apps.yaml` adds the services, and `deploy/compose/monitoring.yaml` the [monitoring](#monitoring). The commands are in [the Compose guide](../../deploy/compose/README.md).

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

### Monitoring

```mermaid
flowchart LR
    host["Host<br/>127.0.0.1, random port"]
    services["market-data, engine,<br/>api, notifier"]
    vm["victoriametrics"]
    blackbox["blackbox"]
    api["api"]
    grafana["grafana"]
    webhook["Webhook of the operator"]

    vm -->|"/metrics, every 15 s"| services
    vm -->|"every 30 s"| blackbox
    blackbox -->|"/v1/signals with a key"| api
    grafana -->|"dashboards, rules"| vm
    host -->|"login as admin"| grafana
    grafana -->|"alerts"| webhook
```

`blackbox` would send its API key to any address that a caller names. So it has no port on the host and is not in the common network: it shares the network `probe` with VictoriaMetrics and the API only, and this network has no way out. Grafana keeps nothing. Its settings are the files in `deploy/monitoring/`, so silences and the state of open alerts are lost with a restart. [ADR 0011](../adr/0011-victoriametrics-for-market-series.md) gives the reasons.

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

## Kubernetes setup

[The Helm guide](../../deploy/helm/README.md) has the commands, the values and the list of allowed connections.

```mermaid
flowchart TB
    client["Browser, API client"]
    traefik["Traefik<br/>HTTPS"]
    subgraph ns["Namespace"]
        subgraph arb["Chart arb"]
            jobs["Jobs: provision-roles,<br/>then migrate"]
            frontend["frontend<br/>2 pods"]
            api["api<br/>2 pods"]
            engine["arbitrage-engine<br/>1 pod for each engine"]
            md["market-data<br/>1 pod for each venue"]
            notifier["notifier<br/>1 pod"]
            grafana["grafana<br/>1 pod"]
            blackbox["blackbox<br/>1 pod"]
        end
        subgraph stores["Chart arb-stores"]
            pg["postgres<br/>volume"]
            nats["nats<br/>volume"]
            redis["redis<br/>memory only"]
            vm["victoriametrics<br/>volume"]
            s3["s3, SeaweedFS<br/>volume"]
        end
    end

    client -->|"HTTPS"| traefik
    traefik -->|"/v1"| api
    traefik -->|"everything else"| frontend
    jobs -->|"before each version"| pg
    engine --> pg & nats & redis
    api --> pg & redis
    notifier --> pg & nats
    md --> nats & vm & s3
    vm -->|"/metrics"| engine & api & notifier & md
    vm --> blackbox -->|"with a key"| api
    grafana --> vm
```

| Topic | Solution |
| --- | --- |
| Two charts | The database must be ready before the jobs of the chart `arb` run. A failed upgrade of the services does not touch the stores |
| Order | Helm runs the two jobs before it changes any service. If one fails, the previous version keeps running |
| Network | Every connection inside the namespace is refused unless a policy allows it. The cluster must have a network plugin that enforces policies |
| Monitoring | The same files as in Compose. Only VictoriaMetrics may connect to `blackbox`, which reaches only the API and the DNS of the cluster. Nobody may connect to Grafana; people use `kubectl port-forward`. No service depends on either, and `monitoring: false` leaves both out |
| Pods | No root, no Linux capabilities, a read-only file system, no access to the Kubernetes API |
| Update | API, page and engines start the new pod first. `market-data` and the notifier stop the old one first |
| Stop | 60 seconds for an engine, 45 for `market-data`, 30 for the API and the notifier. Compose allows 7 |
| Restart | Kubernetes restarts a process that ends |
| Stores | One pod each, without a replica. A lost node means an outage until its volume is available again |

## Start and stop of a service

| Step | Behaviour |
| --- | --- |
| Start | Settings are read and checked. A wrong value ends the process with an error |
| Running | `/health` answers 200. `/ready` answers 200 only if all probes pass within one second |
| `SIGTERM` | `/ready` turns to 503. Open HTTP requests get 5 seconds to finish. Then the background work ends, for example sending the last signals and releasing partitions. **It has no overall time limit** |
| Kill | Compose kills a process 7 seconds after `SIGTERM`. A process killed before it has finished releases nothing |

The table holds for Compose; Kubernetes gives more time. Compose defines no restart policy. A process that ends stays down until someone starts it.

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
| Ingress for the Compose setup | Its page cannot reach the API. `make qa-channels` puts Traefik in front for its tests. The Helm charts have an ingress | None |
| Bot token in the Helm charts | An installation on Kubernetes sends no Telegram messages to users | None |
| Backup of PostgreSQL | Data is lost with the volume | #47, [targets](../operations/targets.md#recovery) |
| NATS logins per service | Everyone on the network may publish | #90 |
| Real market data | Synthetic feeds only | [Market admission](../market-admission.md). Real prices by snapshots are planned (#96), [ADR 0061](../adr/0061-real-prices-by-snapshots.md) |
