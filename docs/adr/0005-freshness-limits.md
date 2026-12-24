# 0005. Limit the age of each leg and the time between legs

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

A signal compares two order books. If one is old, or the two belong to different moments, the profit is not real. An open connection does not prove that data is current: a venue can fall silent.

## Options considered

- Trust an open connection, or the arrival of new messages. Rejected: silence must expire a signal too.
- Use the receipt time when the exchange time is missing. Rejected: an exchange timestamp must never be replaced by the receipt time.
- Check the exchange time of both legs against fixed limits. Chosen.

## Decision

- `max_age_ms`: the largest age of a leg. `max_leg_difference_ms`: the largest difference between the exchange times of the two legs. A value equal to the limit is still allowed.
- The engine checks both limits before it calculates. It also checks open signals on a timer (every 250 ms by default), so they are withdrawn without a new market message.
- Every signal carries `expires_at_ms`. Readers hide it after that time, even if the withdrawal never arrives.
- A repeated book state keeps its original times and cannot renew freshness.

The values belong to the topology file. The demo uses 2,000 ms and 500 ms, the synthetic catalog profile 500 ms and 200 ms. Limits for real data are not chosen.

## Consequences

- Good: an outage of the broker or the engine cannot leave a signal on the screen as current.
- Bad: at a low update rate the legs are often too far apart and signals open and close all the time. This was measured at 1 update per second ([capacity](../operations/capacity.md)).
- Bad: the clocks of the engine and the API must agree. A documented and monitored bound is open work (#90).

## Evidence

- [Contract, "Books, time and identity"](../contracts/v1/README.md), [market admission](../market-admission.md).
- `blockedReason` and `Sweep` in [internal/engine/engine.go](../../internal/engine/engine.go), [deploy/topology/demo.json](../../deploy/topology/demo.json).
