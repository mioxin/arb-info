# 0051. Use go-telegram/bot with long polling

- Status: Accepted, implemented
- Date: 2026-12-21

## Context

The notifier sends messages and must learn about new bindings and requests to join. The state `unknown` ([0045](0045-delivery-outbox.md)) needs a client that does not repeat calls on its own.

## Options considered

- `github.com/go-telegram/bot`: chosen. It has no dependencies, typed errors, a configurable address and no hidden retries.
- The public record names no other library.
- For incoming updates the record chooses long polling and compares it with nothing. With long polling the bot asks Telegram for news and keeps the request open.

## Decision

- The library is used behind a small interface, `telegram.Bot`.
- The leader reads updates one after the other. Handlers can run twice without harm.
- The token is read from a file. The service refuses to start if the token is given in the environment variable `TELEGRAM_BOT_TOKEN`.
- The token is removed from all errors, and the debug mode of the library is never used.

## Consequences

- Good: Telegram needs no access to the system from outside.
- Bad: an update is lost if its handler fails on a database error, or if nobody reads for 24 hours. The user then asks again.

## Evidence

- [Notifier decision, D4, D5 and "Token, sender state and rights"](../decisions/notifier.md).
- [internal/notify/telegram](../../internal/notify/telegram), [go.mod](../../go.mod), PR #80.
