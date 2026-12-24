# 0033. Hash passwords with Argon2id

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

Passwords can be guessed. If the database leaks, each guess must cost much time and memory.

## Options considered

The record names no other algorithm. It takes the second recommended set of values of RFC 9106.

## Decision

- Argon2id with 64 MiB of memory, 3 passes and 4 threads, a salt of 16 bytes and a key of 32 bytes, from `golang.org/x/crypto`.
- The values are stored with each hash. After a login a hash with older values is replaced.
- At most two hashes are calculated at the same time per replica. A request that waits longer than 2 seconds gets 503.
- A login with an unknown name does the same work and gets the same answer as one with a wrong password.

## Consequences

- Good: the values can be raised without a reset of passwords.
- Bad: one hash took 129 to 135 ms on the test machine, and two at once need 128 MiB. The memory limit of the API must allow for that.
- Open: the cost on the production hardware is not measured.

## Evidence

- [Access decision, "Argon2id parameters"](../decisions/access.md), [internal/access](../../internal/access), PR #64.
