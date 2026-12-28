# Documentation

ArbAnalytics compares spot order books of the same asset on several exchanges and reports routes that would leave a profit after fees. It is analytics only. Today it works on synthetic (generated) market data; no exchange is connected yet.

Pick the row that describes you and read from left to right.

| You are | Start with | Then | Look up when needed |
| --- | --- | --- | --- |
| A new developer | [Architecture overview](architecture/overview.md) | [Developer guide](guides/developer.md), [main flows](architecture/flows.md) | [Decisions](adr/README.md), [make targets](reference/make-targets.md) |
| An operator | [Operator guide](guides/operator.md) | [Deployment](architecture/deployment.md), [runbooks](operations/runbooks.md) | [Configuration](reference/configuration.md), [command line](reference/command-line.md) |
| An API integrator | [Integrating with the API](api/README.md) | [Contract](contracts/v1/README.md) and its [OpenAPI file](contracts/v1/openapi.yaml) | [Limits](reference/limits.md), [glossary](reference/glossary.md) |
| A web or Telegram user | [User guide](guides/user.md) | | [Glossary](reference/glossary.md) |

## Architecture

| Page | Question it answers |
| --- | --- |
| [Overview](architecture/overview.md) | What are the parts, and who uses them? |
| [market-data](architecture/market-data.md) | How do raw updates become order books? |
| [arbitrage-engine](architecture/arbitrage-engine.md) | How are signals calculated, stored and projected? |
| [api](architecture/api.md) | How are accounts, REST and WebSocket served? |
| [notifier](architecture/notifier.md) | How do alerts reach Telegram? |
| [Web workspace](architecture/web.md) | How does the browser page work? |
| [Main flows](architecture/flows.md) | What happens step by step? |
| [State machines](architecture/state-machines.md) | Which states exist, and what moves between them? |
| [Data](architecture/data.md) | What is stored where, and who writes it? |
| [Deployment](architecture/deployment.md) | What can be run today, and what is missing? |
| [Quality attributes](architecture/quality.md) | How does it behave under failure, load and attack? |

## Decisions

[Architecture decision records](adr/README.md) state each decision with its reason, one page each. The design notes below are longer and hold the detail for one area.

| Area | Notes |
| --- | --- |
| Market data | [Collector](decisions/collector.md), [archive](decisions/archive.md), [Bybit](decisions/bybit.md), [OKX](decisions/okx.md), [Bitget](decisions/bitget.md), [market admission](market-admission.md) |
| Signals | [Pricing](decisions/pricing.md), [lifecycle](decisions/lifecycle.md), [partitions](decisions/partitions.md) |
| Access and channels | [Access](decisions/access.md), [notifier](decisions/notifier.md), [web](decisions/web.md) |

## Guides and operations

| Page | Content |
| --- | --- |
| [Developer guide](guides/developer.md) | First run, tests, common changes |
| [Operator guide](guides/operator.md) | Start and run the system |
| [User guide](guides/user.md) | Web workspace, alerts, channel |
| [Runbooks](operations/runbooks.md) | What to do when something fails |
| [Local storage and broker](../deploy/compose/README.md) | The Compose files in detail |
| [Helm charts](../deploy/helm/README.md) | Installation on Kubernetes |
| [Targets](operations/targets.md), [load runs](operations/load-runs.md), [capacity](operations/capacity.md) | What is promised, how it is measured, what was measured |
| [Build](build.md), [smoke check](smoke.md) | Images and the basic check of a running stack |

## Reference

[Configuration](reference/configuration.md), [command line](reference/command-line.md), [input files](reference/files.md), [limits](reference/limits.md), [metrics](reference/metrics.md), [make targets](reference/make-targets.md), [database rights](../db/privileges.md), [glossary](reference/glossary.md).

The only definition of the API and of the events is [the contract](contracts/v1/README.md). If another page disagrees with it, the contract is right.
