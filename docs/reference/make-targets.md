# Make targets and CI

Run `make` from the root of the repository. The variables of each target are in [Configuration](configuration.md#checks-and-acceptance-runs).

## Everyday targets

| Target | What it does | Needs |
| --- | --- | --- |
| `make ci-quick` | Whitespace check against `origin/dev`, `go vet`, all unit tests with the race detector, `govulncheck` | Go, `govulncheck` |
| `make ci-local` | Everything that CI runs on a pull request, one after the other. Stops at the first failure | All tools below |
| `make helm-check` | Renders the [Helm charts](../../deploy/helm/README.md) with every values file and validates them | Go, network for the first run, `jq`, `curl`, OpenSSL |
| `make sqlc` | Generates the Go code for SQL queries from `migrations/` and `db/` | Docker |

Run `ci-quick` between changes and `ci-local` once before a push. Both check the files in the working tree, not the last commit. `make ci-local CI_SKIP="qa-smoke qa-load"` leaves steps out.

`ci-local` reads the versions of its tools from the workflow files and warns when an installed one differs:

| Tool | Version |
| --- | --- |
| Go | 1.27.5 |
| Node.js, npm | 22.22.1, 9.2.0 |
| `govulncheck` | 1.9.0 |
| `trivy` | 0.74.0 |
| Docker with Compose, `jq`, Python 3.10 or later with `venv` | Any recent |

## Acceptance runs

An acceptance run starts the real programs, checks their behaviour from outside and removes everything it started. It uses its own ports, passwords and containers, so it does not disturb a local stack. [Tests with real processes](../adr/0016-qa-with-real-processes.md) gives the reason.

| Target | What it proves | Needs | Results |
| --- | --- | --- | --- |
| `make qa-contracts` | API and event schemas, examples and hand-calculated prices | Python packages from `qa/contracts/requirements.txt` | `build/qa-contracts/` |
| `make qa-book` | Recorded order-book streams give the expected books | Go | `build/qa-book/` |
| `make qa-pricing` | Profit calculation for each recorded case | Go | `build/qa-pricing/` |
| `make qa-slice` | One recorded signal from the engine to the web page | Go, Node, Chrome or Chromium | `build/qa-slice/` |
| `make qa-lifecycle` | Signals through NATS, history and Redis, with restarts and outages, and the rights of each NATS user | Docker | `.omo/evidence/qa-lifecycle/` |
| `make qa-replay` | Archive and exact replay, metrics | Docker | `.omo/evidence/qa-replay/` |
| `make qa-access` | Accounts, keys, limits and withdrawal of access | Docker | `.omo/evidence/qa-access/` |
| `make qa-coverage` | Four venues, two engines, handover and loss of the database | Docker | `.omo/evidence/qa-coverage/` |
| `make qa-channels` | Web page and Telegram alerts, against a double of Telegram | Docker, Node, Chrome or Chromium | `.omo/evidence/qa-channels/` |
| `make qa-load` | A short load run; other modes measure capacity, see [Load runs](../operations/load-runs.md) | Docker, Node, Chrome or Chromium | `.omo/evidence/qa-load/` |
| `make qa-alerts` | The [monitoring](../guides/operator.md#monitoring) of the Compose stack: every alert is silent while all is well, fires on its real fault, reaches a webhook and ends; every dashboard panel shows data | Docker, Go, OpenSSL, 4 GB of memory | `.omo/evidence/qa-alerts/` |
| `make qa-k8s` | The Helm charts on a throwaway k3d cluster: installation, browser, network policies, upgrade, broken migration, rollback, new passwords and keys, new installation, collected metrics, orderly stop | Docker, Go, Node, Chrome or Chromium, OpenSSL, network, 6 GB of memory | `.omo/evidence/qa-k8s/` |
| `make qa-smoke` | Images, the Compose stack, the metrics of the services, outages, orderly stop, known vulnerabilities | Docker, `govulncheck`, `trivy`, network | `.omo/evidence/qa-smoke/` |

Without a local Chrome or Chromium the browser runs download one. A failed run keeps its results, which hold the logs of every program.

## CI on GitHub

Each pull request to `dev` starts all workflows, except `kubernetes.yml` and `alerts.yml`: they run only when files change that can affect the installation or the alerts, and again on `dev` after the merge. They call the same targets, so a failure can be repeated locally.

| Workflow | Job | Target | Stored results |
| --- | --- | --- | --- |
| `stage-1.yml` | Whitespace, workflow syntax, file syntax, contracts | `qa-contracts` | `stage-1-contract-acceptance` |
| `stage-2.yml` | Smoke | `qa-smoke` | `stage-2-smoke` |
| `stage-2.yml` | Book replay | `qa-book` | `stage-3-book` |
| `stage-2.yml` | Pricing | `qa-pricing` | `stage-4-pricing` |
| `stage-5.yml` | Vertical slice | `qa-slice` | `stage-5-slice` |
| `stage-6.yml` | Generated SQL code is committed | `sqlc` | none |
| `stage-6.yml` | Signal lifecycle | `qa-lifecycle` | `stage-6-lifecycle` |
| `stage-7.yml` | Archive and replay | `qa-replay` | `stage-7-replay` |
| `stage-8.yml` | Coverage and handover | `qa-coverage` | `stage-8-coverage` |
| `stage-9.yml` | Accounts and permissions | `qa-access` | `stage-9-access` |
| `stage-10.yml` | Web page and Telegram | `qa-channels` | `stage-10-channels` |
| `stage-11.yml` | Short load run | `qa-load` | `stage-11-load` |
| `stage-11.yml` | Helm charts | `helm-check` | none |
| `kubernetes.yml` | Installation on a test cluster | `qa-k8s` | `kubernetes` |
| `alerts.yml` | Faults that must raise an alert | `qa-alerts` | `alerts` |

`qa/ci-local.sh` refuses to run when a workflow calls a target that it does not know, so the two cannot drift apart.

`make helm-check` and `make qa-k8s` download fixed versions of Helm, kubectl, k3d, kubeconform and yq into `build/tools/` and check their SHA-256. When a registry limits downloads, `make qa-k8s` prints `RATE LIMIT`; run it again later. After a run that succeeded it keeps the published images, about 1 GB, outside the checkout: see [`K8S_IMAGE_CACHE`](configuration.md#checks-and-acceptance-runs).

The smoke run fails on a known vulnerability of high or critical severity. An exception needs a written reason and a date of review, see [Smoke test](../smoke.md#vulnerability-policy).
