# 0064. Deploy to Kubernetes with Helm charts

- Status: Accepted, not implemented yet (#88)
- Date: 2026-12-24

## Context

The repository runs the system with Docker Compose on one machine. An installation on Kubernetes needs templates for all services and stores, and settings for each environment.

## Options considered

The record names no alternative, and the reason was not recorded.

## Decision

- Helm fills templates with values and keeps the history of each installation. Its packages are called charts.
- The charts cover all services and stores, with one values file per environment.
- Secrets are created for each service. They never enter the repository or the values.
- Scripts create and remove a cluster for tests. They use their own access file and refuse any other cluster.
- `make qa-k8s` checks installation, upgrade and rollback.

## Consequences

- Good: installation, upgrade and rollback use one tool.
- Bad: templates must be checked for every values file.
- Until this exists, nothing has been tested on Kubernetes.

## Evidence

- Issue #88. No chart exists yet. Today's setup: [compose.yaml](../../compose.yaml), [deploy](../../deploy).
