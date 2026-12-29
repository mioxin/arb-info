# 0064. Deploy to Kubernetes with Helm charts

- Status: Accepted, implemented
- Date: 2026-12-24

## Context

The repository runs the system with Docker Compose on one machine. An installation on Kubernetes needs templates for all services and stores, and settings for each environment.

## Options considered

For the tool, the record names no alternative, and the reason was not recorded. For the shape of the charts:

- One chart for everything. Rejected: the jobs that prepare the database run before Helm installs the rest of their chart, so the database would not exist yet.
- An operator for each store. Rejected: five more components for stores with one pod each.
- Copies of the SQL files, and later of the monitoring files, in the chart. Rejected: they could differ from the originals. The chart holds symbolic links, and `make helm-check` compares the result.

## Decision

- Helm fills templates with values and keeps the history of each installation. Its packages are called charts.
- `arb-stores` holds the stores, `arb` the services, the page, the ingress and the database jobs. There is one values file per environment.
- Jobs create the roles and apply the migrations before any service changes. A rollback never changes the database.
- All connections inside the namespace are refused except the listed ones.
- Images are named by digest.
- Secrets are created for each service. They never enter the repository or the values. No service gets the operator's database login. Its password is in the Secret `arb-postgres`, next to the superuser's, because the job `provision-roles` sets it.
- Scripts create and remove a cluster for tests. They use their own access file and refuse any other cluster.
- An upgrade replaces the pods whose Secret has changed, because the jobs change passwords while the old pods still run.
- `make qa-k8s` checks installation, upgrade, rollback, new passwords, and removal with a new installation.

## Consequences

- Good: installation, upgrade and rollback use one tool.
- Good: on Kubernetes the open ports of SeaweedFS are closed to everyone.
- Bad: that protection depends on the network plugin of the cluster. The charts cannot tell whether it enforces policies.
- Bad: the ingress works with Traefik only, because the page needs a `Content-Security-Policy` and the standard Ingress cannot set headers.
- Bad: each store has one pod. Losing its node is an outage.
- Bad: templates must be checked for every values file.
- Bad: Kubernetes does not replace a store pod that never became ready, so a rollback of the stores can need a deleted pod by hand.

## Evidence

- Issue #88, [the charts and their guide](../../deploy/helm/README.md), [the checks](../../qa/k8s), `make helm-check`, `make qa-k8s`.
