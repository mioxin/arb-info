# 0011. Keep per-second market series in VictoriaMetrics

- Status: Accepted, implemented
- Date: 2026-12-01 (store), 2026-12-15 (series and push), 2026-12-28 (metrics of the services), 2026-12-29 (on Kubernetes)

## Context

Charts need the best prices, the spread and the depth of every market once a second for 30 days. Later the services got metrics of their own, which somebody has to collect.

## Options considered

- PostgreSQL with a time series extension: see [0010](0010-postgresql-without-time-series-extension.md). The reason for VictoriaMetrics was not recorded.
- For writing: a client library, or a plain HTTP request. The request was chosen, because the import endpoint is documented and needs no library.
- For collecting the metrics of the services: VictoriaMetrics itself, its agent `vmagent`, or Prometheus. The store itself was chosen. It reads the same configuration as Prometheus, and a second program would be one more to run, update and watch. An agent is worth it when several stores or networks need one; there is one of each.
- For the alerts: Grafana, or `vmalert` with Alertmanager. Grafana was chosen, because the dashboards need it anyway.
- For the version of Grafana: from 13.2 on, its small image has no data source for Prometheus. Compared on 2026-12-28, each with the high and critical findings of the vulnerability scan:

  | Image | Findings | Supported until |
  | --- | --- | --- |
  | 13.1.13, small | 2, in the Tempo server. Grafana contains only the protobuf types of the Tempo client | 2027-03-20 |
  | 13.4.1, small, with the plugin 13.3.2 added in a build of our own | 6 in the plugin, which would be running; 5 of them in its Go library | 2028-03-08 |
  | 13.4.1, full | About 85, in plugins that are not used | 2028-03-08 |

  13.1.13 was chosen. The build of our own is simple and starts without internet access, but does not pass the scan, and Kubernetes would need the image in a registry, where none of our images is published yet.

- For the number of processes that should run, which the alert "Service down" needs and which differs between Compose and the charts: a second copy of the rule, a number that the chart writes into the rule, or a metric. The metric was chosen: each service reports its own setting `EXPECTED_PROCESSES`. Grafana expands no variables in the query of a rule.

## Decision

- `market-data` takes one sample per market and second and pushes a batch every second to `/api/v1/import/prometheus`. The store keeps 30 days.
- Labels are only `exchange` and `instrument`. The number of `arb_l2_*` series is the number of markets times 6.
- Prices are written only while the book is ready. `arb_l2_ready` is written every second as 0 or 1.
- The values are numeric and serve charts only. Money stays decimal elsewhere.
- A failed push drops its batch. Nothing accumulates.
- The store asks each service for `/metrics` every 15 seconds ([scrape.yaml](../../deploy/monitoring/scrape.yaml)).
- Grafana reads its data source, dashboards, alert rules and the webhook from files. It keeps nothing: a change is made in the file.
- An alert rule returns a value also when all is well, and the threshold decides. So no answer means that the rule cannot see, and that raises an alert too.

## Consequences

- Good: a sample equals the replayed book at the same second, which `make qa-replay` checks.
- Good: an outage of the store does not stop collection.
- Bad: a failed push leaves a hole in the series.
- Bad: while the store is down, every rule is blind. Each one then reports `DatasourceError`, but nobody learns what else is wrong.
- Bad: nothing watches Grafana itself.
- Bad: The support of Grafana 13.1 ends on 2027-03-20. Its vulnerability exceptions end on that day, so `make qa-smoke` fails from then on. Replace the image before that day, best by the build of our own with a plugin that was built with a corrected Go version.
- Bad: `helm upgrade --wait` also waits for Grafana. If it cannot start, the services run, but the release counts as failed until Grafana is corrected or switched off.
- Bad: a new venue changes `EXPECTED_PROCESSES` of every `market-data`, so all of them restart.

## Evidence

- [Archive decision, "Metrics"](../decisions/archive.md), [internal/marketmetrics/metrics.go](../../internal/marketmetrics/metrics.go), [compose.yaml](../../compose.yaml), PR #63. Monitoring: [deploy/monitoring](../../deploy/monitoring), `make qa-alerts`.
