# 0055. Let only the notifier talk to Telegram

- Status: Accepted, implemented
- Date: 2026-12-22

## Context

Users manage bindings, rules and the channel on the web page, so through the API. The actions behind them happen at Telegram.

## Options considered

The record names no alternative.

## Decision

- The API never reads the bot token and never calls Telegram. It writes a request to PostgreSQL, and the notifier acts on it.
- The API checks the grant at the request. The notifier checks grant, user and binding again before each effect.
- A request to join the channel is refused while the rights of the bot in that channel are not confirmed.

## Consequences

- Good: the token exists in one service only.
- Good: a grant removed in between causes neither an alert nor a link.
- Bad: results appear with a delay. The page must read the state again.
- Bad: the API cannot check that the configured name of the bot belongs to the token of the notifier.

## Evidence

- [Notifier decision, "Part 3"](../decisions/notifier.md), [internal/notify/notifyapi](../../internal/notify/notifyapi), PR #82.
