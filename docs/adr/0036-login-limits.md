# 0036. Limit failed logins per client, never lock an account

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

Passwords can be guessed by many attempts. A limit must stop the attacker without shutting out the owner of the account.

## Options considered

- Lock the account for 15 minutes. Rejected in the design review: anyone could lock any user out, and the lock would show which names exist.
- Slow down the whole account. This was the first version. The code review rejected it: one wrong attempt per minute kept the account blocked.
- Limit the pair of user name and client address. Chosen.

## Decision

- After 10 failures one client gets 429 for this name, then one attempt every 90 seconds. A success clears the count.
- Login and registration are limited to 5 per minute and client by default, creation of keys to 10 at once per user.
- The counters live in the memory of each replica and have a fixed maximum size.
- The client address is taken from `X-Forwarded-For` only behind a proxy named in `API_TRUSTED_PROXIES`.

## Consequences

- Good: the owner can log in from another address during an attack.
- Bad: an attacker with many addresses is limited per address, not per account.
- Bad: with several replicas the real limit is the sum of their limits. A wrong proxy setting puts all users in one bucket.

## Evidence

- [Access decision, "Rate limits and failed logins"](../decisions/access.md), findings 3 and 4 in issue #35.
- [internal/access](../../internal/access), PR #64.
