# 0066. Refuse outgoing connections that a pod does not need

- Status: Accepted, implemented
- Date: 2026-12-29

## Context

On Kubernetes the network policies limited who may connect to a pod, but not where a pod may connect to. A service or a store that was taken over could send data to any address, scan the network of the cluster and ask the API server or the metadata service of a cloud provider. Only the probe was limited, because it sends its key to any address that a caller names.

A policy names pods or address ranges. It cannot hold a host name.

## Options considered

- Limit only the pods with secrets. Not chosen: a list of exceptions is harder to check than a rule for all, and a store without a rule is as useful to an attacker.
- Policies with host names, as Cilium and Calico have. Not chosen: they tie the chart to one network plugin.
- A proxy for all traffic to the internet. Not chosen: one more part to run, for one pod that needs the internet today.
- Standard policies, closed by default. Chosen.

## Decision

- Every pod may open only the connections of [the table in the Helm guide](../../deploy/helm/README.md#who-may-connect). The policy `default-deny-egress` refuses all others, also for pods that the charts do not know.
- The stores and the page may open none, not even to the DNS of the cluster.
- The rule for the whole namespace is in the chart `arb`, not in `arb-stores`. `arb-stores` is upgraded first, and the services of a version without rules of their own would lose every store.
- The rule of the database jobs is a hook of Helm, like the jobs. Other policies change only after the jobs, so a new version whose job needs a new target would fail under the rules of the previous one.
- **Only Grafana may reach the internet:** every public IPv4 address, on every TCP port. The receiver of the alerts is in a Secret, so the chart does not know it. Private networks are refused; the value `alertReceiver` opens one.
- **`market-data` and the notifier get no access to the internet yet.** The charts have synthetic prices only and no setting for Telegram. The rule for the venues comes with the real prices (#96), the one for Telegram with that setting.

## Consequences

- Good: a service that was taken over reaches the stores that it uses anyway, and nothing else.
- Bad: a new connection needs a rule. Without it the connection fails, which looks like an outage of the target. `make qa-k8s` installs the charts under the rules and tries every pair, so a missing rule fails there.
- Bad: the DNS of the cluster still answers, and a name can carry data to the outside. Accepted: without DNS the services do not find their stores.
- Bad: a Grafana that was taken over can send data to any public address. It reads what VictoriaMetrics holds, the metrics and the best prices of each market, but no accounts and no signals.
- Bad: k3s limits a new pod only after a moment. In 6 of 6 starts the first forbidden connection still worked, and the next one, 0.05 seconds later, in none. Allowed connections worked after 0.05 to 0.06 seconds. This is a property of k3s; other network plugins may not have it.
- Bad: the rules depend on the network plugin, as those for incoming connections do ([0064](0064-helm-charts.md)). Clusters whose DNS has other labels need the value `dns`.

## Evidence

- Issue #90, [egress.yaml](../../deploy/helm/arb/templates/egress.yaml), scenario 4 of `make qa-k8s` ([policies.sh](../../qa/k8s/policies.sh)).
