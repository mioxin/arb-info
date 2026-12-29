# 0067. Limit requests per user and streams per replica

- Status: Accepted, implemented
- Date: 2026-12-29

## Context

One user could send any number of requests, and many accounts together could open any number of streams. Either can slow the API down for everybody. The limits must not keep a user from taking access away, when a program runs wild or when somebody else uses up the user's requests with a stolen session.

## Options considered

- Count in Redis or PostgreSQL, one limit for all replicas. Rejected: every request would need another store, and the limits exist to protect the replica itself.
- Count per replica, in memory, with the token buckets that login already uses. Chosen.
- One bucket per user. Rejected: a program with a key could block the page on which its user would revoke that key.
- One bucket per key or session. Rejected: a user has up to 10 keys and any number of sessions, so the limit would be no limit.
- Two buckets per user, one for web sessions and one for keys. Chosen.
- Limit requests without a login by address. Rejected for now: many users can share an address, and logins and registrations, the expensive ones, have such a limit already.
- Answer 429 when the replica has no free stream. Rejected: 429 tells a client that it did too much. Here another client did, and another replica may have room, so it is 503.
- Limits as environment variables. Rejected: nobody needs another value yet, and the number of streams depends on a measurement.

## Decision

- Each user has 100 requests at once and then 10 per second for web sessions, and the same again for API keys. More gets 429.
- A replica accepts 200 streams. More gets 503. The limit of 5 per account stays and is checked first, so an account at its own limit learns that.
- Both answers have `Retry-After`. The page and the example client wait that long, at most 60 s, and then a random time.
- Routes that take access away are exempt: logout, revoking keys and invitations, removing grants, disabling users, unlinking Telegram accounts. So are the reads without which the page cannot offer these actions: `GET /v1/me`, `GET /v1/keys`, `GET /v1/telegram/binding`, `GET /v1/admin/users` and `GET /v1/admin/invitations`. A route is limited unless it is registered as exempt.

What a user can end with this: keys, the Telegram link and the session in use. **Another session of the user ends only when it expires, after at most 12 hours, or when an admin disables the account.** No function ends all sessions yet.

The exemption is no new way to flood the API, but it makes such a flood more expensive for the server. Each of these routes needs a valid session or key, whose check costs one query on the pool of 8 connections. A refused request costs that query as well, so such a flood was possible anyway. An exempt request costs more: a read one query more, an action a transaction with three to four more round trips, several times the cost of a refused request. This was not measured. An action changes something only the first time, and a logout ends the session that sent it.

The lists of users and invitations are the exception: their queries have no `LIMIT`, and they use the same pool as the check of credentials. They are exempt all the same, because only admins reach them, accounts exist only by invitation, and a query ends after 2 s. The limit of requests does not keep the lists short: a stolen admin session can create 10 invitations a second, 36,000 an hour (calculated), and an invitation stays in the list until 7 days after it expires. The remedy is a `LIMIT` or pages, which is still to be done.

## Consequences

- Good: a runaway program slows down only the keys of its own user.
- Good: a full replica keeps serving the streams that it has.
- Bad: all sessions of a user share one limit. Somebody with a stolen session can hold the owner's page at 429 with about 10 requests a second, until that session ends.
- Bad: with several replicas the real limit is the sum of their limits, and a restart clears the counts.
- Bad: a refused request still costs the query that checks its credential.
- Bad: 200 is calculated from measurements with 100 streams, not measured in the full system.
- Bad: somebody with a stolen admin session can load the full lists without a limit, and slow down the check of credentials with them.
- Bad: when a replica is full, one account can still hold 5 of its streams while another user gets none.

## Evidence

- [internal/access](../../internal/access), the scenarios 7d and 7e of `make qa-access`, issue #90.
- [Limits](../reference/limits.md#accounts-and-api) with the known gaps, [how 200 was calculated](../operations/capacity.md#streams-of-one-api-process).
- [ADR 0036](0036-login-limits.md) for the limits of logins.
