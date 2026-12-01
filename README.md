# ArbAnalytics

ArbAnalytics is a planned platform for analyzing cross-exchange spot arbitrage in cryptocurrency markets.

The platform will collect market data, check its freshness, and estimate arbitrage opportunities for a given trade size using available liquidity and costs. Each signal will include the underlying data, assumptions, and calculation limits. Stale signals will be withdrawn.

Planned access channels are a web interface, REST API, WebSocket API, and Telegram.

The project is in the design phase. The platform provides analytics only. It does not execute trades, manage funds, or store exchange trading credentials. Estimates do not guarantee execution or returns.

## Stage 1 acceptance

From a Git checkout with Python 3.10 or later, venv and GNU Make, run the contract and reference-fixture checks with these commands.

```sh
python3 -m venv /tmp/arb-contracts-venv
. /tmp/arb-contracts-venv/bin/activate
python -m pip install --only-binary=:all: -r qa/contracts/requirements.txt
make qa-contracts
```

The command validates the REST and event contracts and recomputes the synthetic pricing cases from the saved books and fees. A mismatch returns a nonzero exit status. The JSON report at `build/qa-contracts/report.json` records the Git revision, input digests, tool versions and expected and observed outcomes. Set `QA_REPORT` to choose a different path. Each PR to `dev` retains the report as the `stage-1-contract-acceptance` Actions artifact.
