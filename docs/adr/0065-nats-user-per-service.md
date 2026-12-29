# 0065. Give each service its own NATS user

- Status: Accepted, implemented
- Date: 2026-12-29

## Context

NATS accepted everyone who could reach it. Anybody there could publish order books and signals, read all messages, delete the stream, or ask the engines for a refresh again and again. In Compose that was every container of the network; on Kubernetes the network policies limited it to three services, but a service that was taken over had all rights.

## Options considered

- Passwords in the server settings, as text or as bcrypt hashes. Not chosen: the client sends the password, so a server that was taken over learns it. bcrypt is slow on purpose, which every new connection pays.
- Accounts with JWT, or a service that decides about each login (auth callout). Rejected: both need further parts to run and to secure, for four users that change with a release.
- Key pairs (nkeys) and a list of users in the server settings. Chosen: the server holds public keys only, and the client signs a random value.

## Decision

- Users: `market-data`, `engine`, `notifier` and `operator`. The API gets none, because it does not use NATS. There is no anonymous access.
- Each user may do only what [deploy/nats/nats.conf](../../deploy/nats/nats.conf) lists. Compose and the chart use this one file. NATS does not start with this file alone, so forgotten users do not open it.
- Each user receives the answers to its requests under a prefix of its own, `_INBOX.<user>.`, so that it cannot read those of others.
- The users stay in the default account of the server, so the stored stream remains when the logins are introduced.
- A service logs what NATS refuses, counts it and goes on. It never closes the connection for good.
- An engine or a notifier that NATS does not let listen is not ready until it connects again: such a refusal comes once, and the service would wait for ever.
- The network stays the first barrier: Compose opens no port of NATS on the host, and the network policy of the chart lets in only the three services, and the API to the monitoring port alone.

## Consequences

- Good: a service that was taken over cannot act as another one. `market-data` can only send books. The notifier cannot send a book or a signal of its own making.
- Good: a stolen copy of the server settings lets nobody in.
- Bad: all engines share one user, and all `market-data` processes another. The rights do not separate one engine or venue from another.
- Bad: **JetStream sends its answers to any subject that a request names**, and NATS does not compare it with the rights of the user. An engine or a notifier that was taken over can so have stored signals and answers of the server sent to the subjects of others. Accepted, because NATS has no right that limits this subject, and both services need JetStream.
  - The engine can send anything in this way, also forged order books to the other engines: it publishes the text as a signal and has that message sent to the subject of the books.
  - The notifier can repeat old signals, ask for refreshes and fill the stream. Text that it chose can be part of an answer of the server, but such an answer is no valid book or signal.
  - Neither can confirm messages of another consumer or call JetStream in this way; a test checks both.
- Bad: the right to reset a consumer, which [the services need after a reconnect](../architecture/data.md#after-a-reconnect-to-nats), also allows a reset to any message. A service that was taken over can so skip messages or read old ones again, but only with its own consumer, which it could confirm unread anyway.
- Bad: the engine creates the stream and its consumers, so it can also change their settings. An engine that was taken over could empty the stream or have every new message sent to another subject. Accepted: NATS cannot check the content of a request, and an engine is trusted with all signals anyway. To take this right away, a separate step would have to create the stream and the consumers, before every start on an empty NATS and at every change of their settings.
- Bad: the traffic is not encrypted. Whoever can read the network can read the messages, but not the keys.
- Bad: a new subject needs a right in the file, or NATS refuses it. The acceptance runs use the shipped file with one user for each service and fail when NATS refused anything.
- Bad: a change of keys or rights needs a restart of NATS, and keys change in two steps. NATS could read them again while it runs, but a restart works in the same way in Compose and on Kubernetes, and a single mounted file keeps its old content after it was replaced.

## Evidence

- Issue #90, [who may do what](../architecture/data.md#who-may-do-what-in-nats), `TestPermissions` in [internal/qaproc](../../internal/qaproc/nats_test.go), which `make qa-lifecycle` runs.
- The same decision for PostgreSQL is [0063](0063-direct-postgresql-with-roles.md).
