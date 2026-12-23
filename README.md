# ArbAnalytics

ArbAnalytics is a planned platform for analyzing cross-exchange spot arbitrage in cryptocurrency markets.

The platform will collect market data, check its freshness, and estimate arbitrage opportunities for a given trade size using available liquidity and costs. Each signal will include the underlying data, assumptions, and calculation limits. Stale signals will be withdrawn.

Planned access channels are a web interface, REST API, WebSocket API, and Telegram. The REST and WebSocket contract is in [docs/contracts/v1](docs/contracts/v1/README.md); integration examples are in [docs/api](docs/api/README.md).

Every topology file (`deploy/topology/*.json`) names each preset's `fee_source` and `reviewed_on` date, and all its markets share one quote asset. Topology files are decoded strictly, so a file and the binaries that read it are rolled out, and rolled back, together.

Load, latency and recovery targets, and what a test on one machine can prove about them, are in [docs/operations/targets.md](docs/operations/targets.md); [docs/operations/load-runs.md](docs/operations/load-runs.md) explains `make qa-load`, which measures them.

The project is in the design phase. The platform provides analytics only. It does not execute trades, manage funds, or store exchange trading credentials. Estimates do not guarantee execution or returns.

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
