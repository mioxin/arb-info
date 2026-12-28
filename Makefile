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

# sqlc runs from its digest-pinned image; the generated code is committed.
SQLC_IMAGE ?= sqlc/sqlc:1.31.1@sha256:70f53171d27b2424e9358869975455a6e955a5aa8e58a998a270a6e34e525537

.PHONY: sqlc
sqlc:
	bash qa/sqlc.sh "$(SQLC_IMAGE)"

.PHONY: qa-lifecycle
qa-lifecycle:
	bash qa/lifecycle/run.sh

.PHONY: qa-replay
qa-replay:
	bash qa/replay/run.sh

.PHONY: qa-access
qa-access:
	bash qa/access/run.sh

.PHONY: qa-channels
qa-channels:
	bash qa/channels/run.sh

.PHONY: qa-coverage
qa-coverage:
	bash qa/coverage/run.sh

# LOAD_MODE=ramp|overload|burst measures; docs/operations/load-runs.md.
LOAD_MODE ?= functional

.PHONY: qa-load
qa-load:
	bash qa/load/run.sh "$(LOAD_MODE)"

.PHONY: qa-alerts
qa-alerts:
	bash qa/alerts/run.sh

# Lints, renders and validates the charts of deploy/helm. Needs no cluster.
.PHONY: helm-check
helm-check:
	bash qa/k8s/check.sh

.PHONY: qa-k8s
qa-k8s:
	bash qa/k8s/run.sh

# Local mirror of the PR workflows: ci-quick between fixes, ci-local before
# pushing. CI_SKIP="qa-smoke ..." skips steps by name.
.PHONY: ci-quick
ci-quick:
	bash qa/ci-local.sh quick

.PHONY: ci-local
ci-local:
	bash qa/ci-local.sh full
