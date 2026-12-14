PYTHON ?= python3
QA_REPORT ?= build/qa-contracts/report.json

.PHONY: qa-contracts
qa-contracts:
	$(PYTHON) -B qa/contracts/acceptance.py "$(QA_REPORT)"

.PHONY: qa-smoke
qa-smoke:
	bash qa/smoke/run.sh

.PHONY: qa-book
qa-book:
	bash qa/book/run.sh

.PHONY: qa-pricing
qa-pricing:
	bash qa/pricing/run.sh

.PHONY: qa-slice
qa-slice:
	bash qa/slice/run.sh
