# 0031. Admit users by invitation, with roles and separate grants

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

The system is not open to everyone. Users also differ in what they may use: the web page, the API, personal alerts or the shared channel.

## Options considered

The record names no alternative to invitations, and the reason was not recorded.

## Decision

- An account is created only with an invitation that works once and expires after at most 7 days. The first one is printed by `accessctl`, later ones are created by an admin.
- There are two roles, `admin` and `member`.
- Three grants are given one by one: `api` (own API keys), `bot` (personal alerts) and `channel` (the shared channel). The web page needs none of them.
- Removing the `api` grant also revokes all keys of the user, so that a later grant cannot revive a forgotten or leaked key.
- The last active admin cannot be disabled. Each change is written to an audit table in the same transaction.

## Consequences

- Good: of several simultaneous registrations with one invitation exactly one succeeds.
- Bad: there is no reset of a forgotten password.
- Bad: a grant given back restores neither keys nor the channel membership.

## Evidence

- [Access decision](../decisions/access.md), [migrations/00004_access.sql](../../migrations/00004_access.sql), [cmd/accessctl](../../cmd/accessctl), `make qa-access`, PR #64.
