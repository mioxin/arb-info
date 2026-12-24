# 0032. Use random sessions and API keys and store only their hashes

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

A browser and a program both need to prove who they are. An admin must be able to end their access at once.

## Options considered

- A slow password hash for these secrets. Rejected: it helps only for secrets that can be guessed. These have 32 random bytes.
- API keys that can create further keys. Rejected in the design review: a leaked key could make others that survive its own revocation.
- Random secrets, checked in PostgreSQL by their hash. Chosen.

## Decision

- Sessions, API keys, invitations and binding links are 32 random bytes with a prefix for their type. PostgreSQL holds only the SHA-256 value. The secret is shown once.
- A session lives for 12 hours. Its cookie `__Host-arb_session` cannot be read by scripts and is sent only over HTTPS.
- A key has the scopes `read` or `settings`. Keys cannot manage keys or use the admin functions; this needs a web session.
- Every request is checked with one query and without a cache. If the database does not answer, the reply is 503 and never access.

## Consequences

- Good: a committed revocation stops the next request on every replica.
- Good: prefixes let a scan find leaked secrets in logs.
- Bad: every request needs PostgreSQL.

## Evidence

- [Access decision](../decisions/access.md), findings 1 and 8 in issue #35.
- [internal/access](../../internal/access), PR #64.
