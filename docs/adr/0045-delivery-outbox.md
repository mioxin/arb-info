# 0045. Send alerts from a PostgreSQL outbox and never repeat an unknown result

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

A message to Telegram cannot be part of a database transaction. If the answer is lost, nobody knows whether the message arrived.

An **outbox** is a table of messages to send. It is filled in the same transaction as the event that causes them.

## Options considered

- Send directly while reading the stream. Not chosen: a repeated event would send twice, and a wait demanded by Telegram would block the consumer. This reason is reconstructed from the design and was not recorded.
- Send again after a lost answer. Rejected: it can produce a duplicate.
- An outbox with a separate state for unknown results. Chosen.

## Decision

- The consumer only inserts deliveries. A sender reads them, takes the rate limits, claims one row and checks validity and rights again right before the call.
- A delivery is `sent` only with the message ID of Telegram.
- If the request was written and no clear answer came, the delivery is `unknown`. It is never sent again.
- A clear refusal with a waiting time is retried, at most 5 attempts in total. Expired alerts are not sent.

## Consequences

- Good: a lost answer never causes a duplicate, and every alert has a visible result.
- Bad: an `unknown` result may hide one missed alert. Delivery exactly once is not promised.

## Evidence

- [Notifier decision, D2 and "Delivery state machine"](../decisions/notifier.md), issue #39.
- [internal/notify](../../internal/notify), scenarios 7 to 9 of `cmd/channels-verify`, PR #77, #80 and #85.
