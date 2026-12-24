# 0003. Compare assets by verified identity, not by symbol

- Status: Accepted, implemented for synthetic assets
- Date: 2026-11-30

## Context

Two venues can use the same symbol for different things, for example a native coin and a wrapped or bridged token. Comparing them would show a profit that does not exist.

## Options considered

- Match markets by symbol. Rejected: equal symbols do not prove that two markets are comparable.
- Give every asset an identity of its own and map each market to it. Chosen.

## Decision

Every market names a base and a quote asset ID, such as `synthetic:BTC`. Both IDs must match on the two legs of a signal. A wrapped or bridged token gets its own ID. The engine rejects a book whose asset IDs differ from its configuration. All markets of one topology must share one quote asset.

## Consequences

- Good: a wrong mapping fails instead of giving a signal.
- Bad: somebody must verify each real asset per venue before it is used. This has not been done for any real asset; #96 asks for at least one.

## Evidence

- [Market admission, "Catalog provenance and use"](../market-admission.md).
- `Engine.Apply` in [internal/engine/engine.go](../../internal/engine/engine.go), `normalize` in [internal/topology/topology.go](../../internal/topology/topology.go).
