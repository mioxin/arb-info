# 0049. Use one private channel and approve each member

- Status: Accepted, implemented
- Date: 2026-12-15; the rule for changing the channel 2026-12-22

## Context

Shared alerts go to a Telegram channel. Only users with the `channel` grant may read it, and they must leave when they lose the grant.

## Options considered

- One link for everybody. Not chosen: it does not show who joins.
- A link per user that creates a request to join. Chosen.
- Store the channel with each membership, so that the channel can be changed freely. Named as a possible later step, not implemented.

## Decision

- One private channel is configured. The bot must be its administrator with the needed rights.
- Each user gets a link for 24 hours. The bot approves a request only from the bound account of that user.
- The notifier removes accounts that lost their right, and unknown accounts that join later.
- The channel can be changed only after all members are removed.

## Consequences

- Good: a lost right reaches Telegram within 10 seconds per user while the bot keeps its own rights.
- Bad: the bot cannot list members who joined before it managed the channel. The channel should be new.
- Bad: if the old channel is gone, an operator must correct the rows by hand before the channel can be changed.

## Evidence

- [Notifier decision, "Membership state machine" and "Channel change"](../decisions/notifier.md), issue #39.
- [internal/notify/channel.go](../../internal/notify/channel.go), [internal/notify/updates.go](../../internal/notify/updates.go), PR #80 and #82.
