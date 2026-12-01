PYTHON ?= python3
QA_REPORT ?= build/qa-contracts/report.json

.PHONY: qa-contracts
qa-contracts:
	$(PYTHON) -B qa/contracts/acceptance.py "$(QA_REPORT)"
