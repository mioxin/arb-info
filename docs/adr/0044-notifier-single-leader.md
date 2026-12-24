# 0044. Run the notifier as its own consumer with one leader

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

Alerts follow the same signals as history. Telegram allows only one caller that reads updates for a bot, and it limits the messages of a bot as a whole.

## Options considered

- Evaluate alert rules inside the history consumer. Not chosen: a faulty rule could stop history as well. This reason is reconstructed from the design and was not recorded.
- Several active notifiers. Rejected: they would only collide at Telegram.
- A separate consumer with one active process and any number of standbys. Chosen.

## Decision

- The notifier reads the stream through its own durable consumer, `notifier`, with the same offset and fence rules as history.
- The leader is the process that holds an advisory lock in PostgreSQL. A lock of this kind disappears with its connection.
- The leader checks its connection every second. If the last good check started more than 2.5 seconds ago, it sends nothing.
- The leader also runs everything that talks to Telegram.

## Consequences

- Good: a second process takes over without an operator, within about 7 seconds.
- Good: no extra system is needed to choose the leader.
- Bad: a standby does no work, so more processes do not make the notifier faster.

## Evidence

- [Notifier decision, "Part 1 decisions" and D1](../decisions/notifier.md), issue #39.
- [internal/notify/leader.go](../../internal/notify/leader.go), PR #77 and #80.
