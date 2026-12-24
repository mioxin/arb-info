# 0048. Bind a Telegram account by a one-time link

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

Personal alerts must reach the right person. The system has to know which Telegram account belongs to which user.

## Options considered

- Let the user type a chat ID. Rejected: it proves nothing.
- A link with a secret that the user opens in Telegram. Chosen.

## Decision

- The page shows a link to the bot with a token that is valid for 10 minutes and works once. Only its hash is stored.
- The bot accepts the token only in a private chat and only from an enabled user with the `bot` grant.
- A Telegram account belongs to at most one user. A second user is refused. A new account replaces the old one of the same user.

## Consequences

- Good: only somebody who holds both the web session and the Telegram account can bind them.
- Bad: whoever gets an unused link within the 10 minutes can use it. The page therefore shows the bound account, and each binding is recorded.

## Evidence

- [Notifier decision, D4 and "Residual risks"](../decisions/notifier.md), issue #39.
- [internal/notify/notifyapi/binding.go](../../internal/notify/notifyapi/binding.go), [internal/notify/updates.go](../../internal/notify/updates.go), PR #80 and #82.
