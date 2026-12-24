# 0001. Provide analytics only, never trade

- Status: Accepted, implemented
- Date: 2026-11-30

## Context

The system compares prices of the same asset on several exchanges. A result could be shown to people, or used to place orders automatically.

## Options considered

The record names no alternative.

## Decision

The system calculates and shows estimates. It does not execute trades, manage funds, check balances or store exchange trading credentials. API keys of this system give access to its own data only.

The reason was not recorded.

## Consequences

- Good: no exchange trading key can leak from the system, because none is stored.
- Bad: every result is an estimate. Balances on both exchanges are assumptions, and the signal says so ([0007](0007-prefunded-taker-model.md)).

## Evidence

- [README](../../README.md), first published on 2026-11-30.
- [Contract, "Money and reproducibility"](../contracts/v1/README.md): balances are assumptions.
