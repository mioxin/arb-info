# 0050. Test against a Telegram double and keep the live run optional

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

The notifier must behave well when Telegram is slow, refuses a message or loses an answer. The real service does not produce such faults on request.

## Options considered

- A real bot on every pull request. Not chosen: a pull request would need its secret token, and the faults could not be forced. This reason is reconstructed from the design and was not recorded.
- An own double of the Bot API, plus a live run by hand. Chosen.

## Decision

- `internal/notify/telegramtest` imitates the parts of the Bot API that are used. It can delay, refuse and lose answers, and it records every call.
- `cmd/telegram-fake` serves it on the local machine only. The notifier accepts another API address only with an explicit setting and only on a loopback address, because each request carries the token.
- A guided run against the real Telegram exists beside it. It is not part of the pull request checks.

## Consequences

- Good: rare faults are tested on each pull request without a secret.
- Bad: the double can differ from Telegram. A live run on 2026-12-23 confirmed the main paths; refusals by rate limit, lost answers and a rejected token are shown only on the double.

## Evidence

- [Notifier decision, D5 and "Guided live run"](../decisions/notifier.md), issue #39.
- [internal/notify/telegramtest](../../internal/notify/telegramtest), [cmd/telegram-fake](../../cmd/telegram-fake), PR #80, #85 and #93.
