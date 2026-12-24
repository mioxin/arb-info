# ArbAnalytics

ArbAnalytics analyzes cross-exchange spot arbitrage in cryptocurrency markets. It rebuilds order books, checks that they are fresh, and calculates for given trade sizes whether buying on one exchange and selling on another would leave a profit after fees. A signal states its assumptions and expires; it is withdrawn when the opportunity ends or a book becomes stale.

Signals are available in a web workspace, over REST and WebSocket, and as Telegram alerts.

The platform provides analytics only. It does not execute trades, manage funds, or store exchange trading credentials. Estimates do not guarantee execution or returns.

**Current state.** The four services, the web workspace and the operator tools work together in a local stack. They run on synthetic (generated) market data: no exchange is connected yet. A production deployment does not exist yet either; [what is missing](docs/architecture/deployment.md#what-is-missing) lists the gaps.

## Start here

All documentation starts at [docs/README.md](docs/README.md), with a reading path for developers, operators, API integrators and users.

To see signals in a browser without containers or a login, install Go and Node.js in the versions named in [docs/build.md](docs/build.md) and run these commands from the repository root:

```sh
(cd frontend && npm ci && npm run build)
go run ./cmd/slice-stand -pace 60 -delay-start 15s
```

Open `http://127.0.0.1:8901` within 15 seconds. The stand replays a recorded case through the real engine, API handler and web page. Stop it with Ctrl+C.

The [developer guide](docs/guides/developer.md) continues from here, and the [operator guide](docs/guides/operator.md) starts the whole system.

## Topology and targets

A topology file lists the markets and presets that a deployment compares. Every topology file (`deploy/topology/*.json`) names each preset's `fee_source` and `reviewed_on` date, and all its markets share one quote asset. Topology files are decoded strictly, so a file and the binaries that read it are rolled out, and rolled back, together.

Load, latency and recovery targets, and what a test on one machine can prove about them, are in [docs/operations/targets.md](docs/operations/targets.md); [docs/operations/load-runs.md](docs/operations/load-runs.md) explains `make qa-load`, which measures them.

## Local CI

Run `make ci-quick` between fixes: `go vet`, unit tests with the race detector, `govulncheck` and the whitespace check against `origin/dev`, without Docker. Run `make ci-local` once before pushing: it runs every pull request workflow check in sequence and stops at the first failure. It reads the pinned tool versions from `.github/workflows` and needs Docker, `jq`, Python 3 with venv, Node and npm at the versions the workflows pin, `govulncheck` and `trivy`; Go may download the toolchain the workflows pin in `GOTOOLCHAIN`. Both targets check the working tree, not the pushed commit. Skip steps by name with `CI_SKIP`, for example `make ci-local CI_SKIP="qa-smoke"`.

## Stage 1 acceptance

From a Git checkout with Python 3.10 or later, venv and GNU Make, run the contract and reference-fixture checks with these commands.

```sh
python3 -m venv /tmp/arb-contracts-venv
. /tmp/arb-contracts-venv/bin/activate
python -m pip install --only-binary=:all: -r qa/contracts/requirements.txt
make qa-contracts
```

The command validates the REST and event contracts and recomputes the synthetic pricing cases from the saved books and fees. A mismatch returns a nonzero exit status. The JSON report at `build/qa-contracts/report.json` records the Git revision, input digests, tool versions and expected and observed outcomes. Set `QA_REPORT` to choose a different path. Each PR to `dev` retains the report as the `stage-1-contract-acceptance` Actions artifact.
