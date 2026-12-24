# 0004. Describe all interfaces as versioned JSON contracts

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

The same signal goes through NATS, REST and WebSocket. Services and clients need one definition of it before they are written.

## Options considered

The record names no alternative. The reason for JSON over a binary format was not recorded.

## Decision

- REST is described in OpenAPI 3.1, messages in JSON Schema (Draft 2020-12), with valid and invalid examples for each event type.
- Frames are UTF-8 JSON with a `type` field. The major version is part of the REST path and of the message type, for example `signal.upsert.v1`.
- Money, prices and quantities are decimal strings ([0021](0021-exact-decimal-arithmetic.md)). Times are integer Unix milliseconds. Integers stay in the range that JSON readers keep exactly.
- A producer may add optional fields. Changed required fields, units or meanings need a new major version.

[docs/contracts/v1](../contracts/v1/README.md) is the only API contract.

## Consequences

- Good: contracts and examples are checked by `make qa-contracts` on every pull request.
- Bad: JSON is larger and slower to parse than a binary format. Its share of the cost was not measured.
- Bad: the OpenAPI document was not checked against the actual responses of the API when its last part was added (PR #82).

## Evidence

- [Contract v1](../contracts/v1/README.md), [qa/contracts](../../qa/contracts), PR #55 and #57.
