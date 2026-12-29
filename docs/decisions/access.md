# Registration, sessions, API keys and grants (stage 9)

Status: accepted and implemented for epic #35 (tasks #36, #37, #38) after a design review; the review outcome is at the end.

## Scope

Spec §3.4, §3.5 (access checks at the API boundary, bounded revocation time), §6, plan item 9 and the plan's access row (CSRF protection of changing browser requests):

- registration only with a valid one-time invitation; own ArbAnalytics user id;
- roles `admin` and `member`; independent grants `api`, `bot`, `channel`;
- a member manages only their own API keys and personal settings; admins manage invitations, grants, users and anyone's keys;
- passwords with Argon2id, parameters stored with the hash, cost measured;
- API keys from `crypto/rand`, shown once, stored as a hash, revocable and replaceable;
- revocation: a new request fails once the revocation commits; an open WebSocket closes within **5 s**, recorded in the API contract with close code 4401;
- rate limits on login, registration and key issuance; audit of grants, keys, invitations and users; no secrets in logs.

Out of scope, with owners: Telegram binding and channel delivery, and the login/registration screens (stage 10; until then the real-stack UI receives 401 from the data API); general REST/WS request rate limits and connection caps per spec §3.5 (this stage adds only a cap of 5 open streams per account; the rest came with stage 11, see [ADR 0067](../adr/0067-request-and-stream-limits.md)); password reset.

## Model (migration `00004_access.sql`)

| Table | Content |
| --- | --- |
| `users` | `user_id` uuid, `username` unique (ASCII `[a-z0-9._-]{3,32}`, stored lower-case), `password_hash` (PHC string `$argon2id$v=19$m=…,t=…,p=…$salt$hash`), `role` (`admin`/`member`), `disabled_at`, `created_at` |
| `invitations` | `invitation_id`, `token_hash` (SHA-256, unique), `role`, `grants text[]` (`CHECK grants <@ '{api,bot,channel}'`), `created_by`, `expires_at` (≤ 7 days after creation), `consumed_by`, `consumed_at`, `revoked_at` |
| `grants` | primary key `(user_id, scope)`, `CHECK scope IN ('api','bot','channel')`, `granted_by`, `granted_at` |
| `sessions` | `session_id`, `token_hash` unique, `user_id`, `created_at`, `expires_at` (12 h), `revoked_at` |
| `api_keys` | `key_id`, `user_id`, `name`, `secret_hash` unique, `scopes text[]` (`CHECK scopes <@ '{read,settings}'`, non-empty), `created_at`, `revoked_at`, `last_used_at` |
| `user_settings` | `user_id`, `preset_version`, `requested_quote`, `updated_at` |
| `access_audit` | `audit_id`, `at`, `actor_user_id`, `action`, `target`, `detail jsonb` (never secrets); `arb_api` gets INSERT and SELECT only, and `arb_notifier` adds rows through `arb.record_notifier_audit` |

Secrets are 32 random bytes from `crypto/rand`, base64url, with a type prefix so scanners and the leak check find them: invitation `arbi_…`, session `arbs_…`, key `arbk_…`, and since stage 10 the Telegram binding token `arbt_…`. They are high-entropy, so SHA-256 is the right verifier (a slow hash only helps low-entropy secrets) and lookups are by the unique hash; no secret is compared or logged in clear. Keys are displayed by `key_id` and name, never by secret bytes. Every other time handling uses PostgreSQL `now()`.

## Flows

- **Bootstrap.** `cmd/accessctl invite -role admin -grants api,bot,channel -ttl 24h` (run by the operator with `POSTGRES_DSN` of the role `arb_api`, e.g. `go run ./cmd/accessctl`) prints one invitation once. Later invitations come from `POST /v1/admin/invitations`.
- **Register** `POST /v1/auth/register {invitation, username, password}`. A cheap `SELECT` rejects an unknown, expired, revoked or consumed invitation before any hashing. Then the password is hashed outside the transaction, and one transaction runs `UPDATE invitations SET consumed_at = now() WHERE token_hash=$1 AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > now() RETURNING role, grants`, inserts the user, records the consumer, inserts the grants and the audit row. Of concurrent registrations exactly one `UPDATE` matches (row lock, re-check after the lock under READ COMMITTED); the others get 409. A username conflict rolls everything back and leaves the invitation usable. Password length 12–128 bytes.
- **Login** `POST /v1/auth/login` sets the session cookie: `__Host-arb_session` with `Secure; HttpOnly; SameSite=Strict; Path=/` and no `Domain` (`API_INSECURE_COOKIES=1`, for loopback QA only, drops `Secure` and uses `arb_session`). Unknown users and wrong passwords get the same 401 after the same Argon2 work (a dummy hash). `POST /v1/auth/logout` revokes the session.
- **Keys** (web session only): `GET/POST /v1/keys`, `DELETE /v1/keys/{id}`, `POST /v1/keys/{id}/rotate` (revoke and issue in one transaction). Creating needs the `api` grant; at most 10 active keys per user. The secret appears only in the creation response. Another user's key id is 404.
- **Settings** `GET/PUT /v1/settings` for the caller only, validated against the topology views. A key needs scope `read` to read and `settings` to write. A row exists only after the first `PUT`; until then `GET` returns the topology default.
- **Identity** `GET /v1/me` returns the caller's id, name, role and grants.
- **Admin** (role `admin`, web session only): `POST /v1/admin/invitations`, `DELETE /v1/admin/invitations/{id}`, `GET /v1/admin/users`, `PUT/DELETE /v1/admin/users/{id}/grants/{scope}`, `POST /v1/admin/users/{id}/disable`, `DELETE /v1/admin/keys/{id}`. Removing the `api` grant also revokes every key of that user in the same transaction (owner decision), so granting it again cannot revive a forgotten or leaked key; a grant change that changes nothing writes no audit row. The last active admin cannot be disabled. Every change writes `access_audit` in the same transaction.
- **Housekeeping.** Each replica deletes sessions and invitations expired, and keys revoked, more than 7 days ago once an hour (idempotent); one failing purge does not stop the others. The notify API's purges run beside it (`notifier.md`, part 3). Key lists show the newest 100.

## Authorization at the API boundary

- Middleware composed in `lifecycle.NewAPI` (the stage 5 stand keeps using `api.NewServer` unchanged) resolves the caller from `Authorization: Bearer arbk_…` or the session cookie into a `Principal{user, role, grants, kind, scopes, settings}` with **one indexed query** per request, with a 1 s timeout and no cache, so a committed revocation of a key, session, grant or user fails the next request on every replica. A database error is **503** with `Retry-After`, never 401 and never allow. Credentials are never accepted in a query string.
- API keys authenticate only the data endpoints (`/v1/signals`, `/v1/stream`, later `/v1/history`), `/v1/settings`, `GET /v1/me` and, with the `settings` scope for reads too, `/v1/rules` and `/v1/deliveries` (stage 10), and always require the `api` grant. Web sessions reach the data endpoints without an extra grant (the web UI is every member's base product), plus key management, logout and, for admins, `/v1/admin/*`. A saved view that left the topology falls back to the default view.
- `last_used_at` is written only when older than one minute.
- 401 for a missing, invalid, revoked or expired credential; 403 for a missing grant, scope or role.

## CSRF and origins

- Every unsafe method, including login, register and logout, passes `http.CrossOriginProtection` (stdlib, Go ≥ 1.25), which checks `Sec-Fetch-Site`/`Origin` against the host; this also covers the same-site `arb-staging` subdomain that `SameSite` cannot. Bearer-key clients send no `Origin` and pass.
- WebSocket: the credential is checked before `websocket.Accept`, which keeps coder/websocket's default origin check (Origin host must equal the request host; `InsecureSkipVerify` and `OriginPatterns` are forbidden). UI and API are served from one ingress host.

## Revocation of open WebSockets (≤ 5 s)

- Each replica keeps a registry of open streams (at most 5 per account) and checks them over its own single-connection pool, so request load cannot starve the sweep. The registry holds each stream's credential and the start time of its last successful check. Every 1 s one batched query (1 s timeout) re-validates all of them — key or session revoked or expired, grant removed, user disabled. Invalid streams are closed with 4401 `access revoked`.
- **Fail closed:** a stream whose last successful check started more than 2.5 s ago is closed with 1011 `access unverifiable`: one failed sweep is tolerated, the second closes the stream (about 3 s after the outage starts). A PostgreSQL outage therefore drops live streams, consistent with `api` becoming unready without PostgreSQL.
- Closing cancels the stream's request context with a cause; the handler goroutine itself writes the close frame, and a write in flight is aborted by the same cancellation, so a slow client cannot delay it. The peer reader runs on a context without that cancellation, because a cancelled read would tear the connection down before the close frame. Bound: 1 s sweep + 1 s query ≈ 2 s, within the contract's 5 s.
- No LISTEN/NOTIFY: the sweep alone meets the bound with one mechanism; it was cut in review.

## Rate limits and failed logins

- Client IP: `API_TRUSTED_PROXIES` (CIDR list, default empty). The client IP is the rightmost `X-Forwarded-For` hop not in that list when `RemoteAddr` is trusted; otherwise `RemoteAddr`. A hop may carry a port (`1.2.3.4:5678`, `[2001:db8::1]:5678`, as some proxies write it); the port is dropped (owner decision). A malformed chain falls back to the proxy's own address, which would put every client behind it in one bucket, so it is logged (at most once a minute). The ingress must append the client address to `X-Forwarded-For`; which ingress is chosen at the deployment stage.
- Token buckets (`golang.org/x/time/rate`), in memory, per replica (the effective limit is N replicas × the limit), in maps capped at 10,000 entries with idle eviction: login and register per client (`API_RATE_AUTH_PER_MINUTE`, default 5 a minute, burst 5; an invalid value fails startup); key issuance, creation and rotation alike, per user (burst 10, then one every 6 s). 429 with `Retry-After`. IPv6 clients are keyed by their /64.
- A login that no account can match (username outside the pattern, or a password over 128 bytes) gets 401 before any hashing or limiter bookkeeping, so limiter keys stay bounded by the username pattern.
- Failed logins per username **and** client: after 10 failures that pair gets 429 until a token refills (one every 90 s); a success clears it. Nothing is stored per account, so a guesser cannot lock the owner out from another address, and the answer does not depend on whether the account exists. (The first draft throttled the whole account; code review showed one wrong guess a minute would keep it locked indefinitely, so the account-wide throttle was dropped.) Accepted trade-off: a guesser spread over many addresses is limited per address (10, then one every 90 s, per replica) and by the Argon2 cost, the hashing semaphore and the 12-byte password minimum, not per account.
- Argon2 runs under a semaphore of 2 per replica, acquired with a 2 s deadline (below the server's 3 s write timeout); on timeout 503 with `Retry-After`. It covers login, the dummy verification and registration.
- Requests per user and streams per replica (stage 11): every request with a valid session or key takes a token of its user, sessions and keys apart (burst 100, then 10 a second); a replica holds at most 200 streams. Routes that take access away are exempt (`Route.Exempt`, and `exempt` in `access.Handler`), and unlinking a Telegram account no longer shares the limit of rule changes. The reasons are in [ADR 0067](../adr/0067-request-and-stream-limits.md).

## Argon2id parameters

RFC 9106 second recommended option: `m = 64 MiB, t = 3, p = 4`, 16-byte salt, 32-byte key, in a PHC string so parameters can be raised and old hashes still verify (rehash after a successful login when the parameters are older). Peak memory per replica is 2 × 64 MiB; the pod memory limit must include it. `go test -bench Argon2 ./internal/access` measures the cost; the CI runner's value is recorded in the evidence, and the target node's value is recorded before release.

## Libraries

| Need | Choice | Reason |
| --- | --- | --- |
| Password hash | `golang.org/x/crypto/argon2` (in the module graph) | Go team's RFC 9106 implementation; named by the plan. |
| Rate limit | `golang.org/x/time/rate` v0.16.0 (new; Go team, BSD-3) | Standard token bucket, no dependencies. |
| CSRF | stdlib `net/http.CrossOriginProtection` | Built in since Go 1.25; no token plumbing. |
| SQL | sqlc + pgx (existing `make sqlc`) | Project convention. |

## Compatibility

- `api` receives its own `api.env` in Compose (role `arb_api`) and already goes unready without PostgreSQL; it now opens a pgx pool (`MaxConns 8`) plus one connection for the stream sweep. Since stage 10 it also opens a log pool (`MaxConns 4`, `plan_cache_mode=force_custom_plan`, `statement_timeout=5s`) for the long lists, `GET /v1/history`, `GET /v1/deliveries` and `GET /v1/admin/deliveries`, so these reads cannot starve credential checks; they share its 4 connections with each other: up to 13 server connections per API replica, which `max_connections` must cover. An asset-only history filter has no index of its own; with few assets each covers a large share of the events, and the statement timeout caps the worst case. Credential checks run under a 1 s timeout and every other database operation, transactions included, under 2 s.
- Least privilege: until migration 00009 the engine shared the role `arb_app` with `api`, so it could read password hashes and write grants. Now `arb_app` is the engine's role alone and is refused on every access table. `api` and `accessctl` log in as `arb_api`. The notifier (`arb_notifier`) reads `grants` and the columns `user_id`, `username` and `disabled_at` of `users`, because the statements that send and bind check them, and no other access table. The rights are listed in `db/privileges.md`; `make qa-access` compares them with the database before its scenarios.
- No authentication bypass exists. The stage 6 lifecycle harness seeds a user with the `api` grant and a key through `internal/access` and sends it as a bearer.
- The contract (`docs/contracts/v1/README.md`, `openapi.yaml`) records the auth, key, settings and admin paths, the cookie name `__Host-arb_session`, the 5 s revocation bound and close codes 4401/1011.

## Verification: `make qa-access`

A disposable PostgreSQL, Redis and NATS stack; the real engine plus two `api` replicas on one database (`API_TRUSTED_PROXIES=127.0.0.1/32`, so the harness sets client IPs through `X-Forwarded-For`); `cmd/access-verify` checks and records:

1. **competing registrations**: 8 concurrent registrations (the plan asks for two) with one invitation on both replicas from distinct client IPs → exactly 1 × 201 and 7 × 409, no 429 or 503; consumed, expired and revoked invitations are refused;
2. **token replay**: a logged-out session, a revoked key and a rotated-away key are 401; an invitation cannot be reused;
3. **cross-user**: member B gets 404 on A's key, cannot change A's settings, cannot reach admin endpoints or grant itself scopes (403); a key cannot manage keys;
4. **expiry**: a session whose `expires_at` the harness moves into the past (superuser SQL by token hash) is 401;
5. **second-replica revocation**: a key revoked through replica 1 fails the next request on replica 2; an open WS on replica 2 with that key closes with 4401 within 5 s; the same for a removed `api` grant (whose keys stay 401 after the grant is restored), a disabled user and a direct SQL revocation (no API involvement);
6. **fail closed**: with PostgreSQL frozen (`docker compose pause`), REST answers 503 (not 401) and open streams close within 5 s; after `unpause` the key works again;
7. **rate limit and failed logins**: with the limit set to 30 a minute, logins beyond the burst from one address get 429 with `Retry-After` (a token or two may refill while slow hashing spends the burst); after 10 failed logins for one username from one client that client gets 429 even with the right password, while the owner logs in from another address;
8. **CSRF**: a cross-origin `Sec-Fetch-Site: cross-site` POST with a valid cookie is refused; a cross-origin WS upgrade is refused;
   - **notify endpoints** (scenario 7c, stage 10): binding links need a web session and the `bot` grant and are limited to 5; rules need a session or a `settings` key; another member's rule is 404; members get 403 on the notify admin endpoints; an admin ends another user's unused links. Before the scenarios the gate runs the `notifyapi` tests as `arb_api` on the same PostgreSQL;
   - **requests per user** (scenario 7d, stage 11): a key that uses up its burst on replica 1 gets 429, while the same user's session, another user and replica 2 get 200; with the session's requests used up too, the user still revokes the key and logs out;
   - **streams of all users** (scenario 7e, stage 11): 40 accounts open 200 streams on replica 1, the next one gets 503, replica 2 accepts it, and a stream that ends frees its place;
9. **secret leakage**: every secret of the run (passwords, invitations, session tokens, keys, binding tokens) is searched for in all service logs, PostgreSQL logs, harness output, `accessctl` output and evidence files; none may appear (evidence keeps only SHA-256 prefixes).

## Review outcome

All findings are adopted:

| Finding | Resolution |
| --- | --- |
| A leaked key could mint sibling keys | Keys authenticate only data and settings; key management, logout and admin need a web session |
| CSRF undesigned; staging is same-site | `http.CrossOriginProtection` on unsafe methods, `__Host-` cookie, default WS origin check |
| Client IP behind the ingress | `API_TRUSTED_PROXIES` with rightmost-untrusted XFF; configurable limits; per-user key limit |
| Lockout = account DoS and enumeration oracle | Failed logins limited per username and client in memory; no account-wide lock |
| Sweep fails open on DB loss; LISTEN/NOTIFY unnecessary | Sweep only (every 1 s, 1 s query timeout), fail closed after two failed sweeps, REST 503 on DB error |
| qa scenario 1 contradicted the rate limit | Distinct client IPs via trusted XFF; assert zero 429/503 |
| `API_AUTH=disabled` bypass | Removed; lifecycle harness authenticates |
| Code review: account throttle was an indefinite lockout; no DB timeouts outside auth; sweep shared the request pool; rotation bypassed the key limit; stale saved view broke reads; fail-closed test accepted any close code | Per-client failure limit; 1 s/2 s timeouts on every query; own sweep connection; rotation limited and needs the api grant; fallback to the default view; qa asserts 1011 |
| Hashing before invitation check, hot-path writes, key format, audit mutability, TTL caps, last admin, housekeeping, contract | All adopted as written above |
| Second code review: failed-login limiter keys held unvalidated usernames up to 16 KiB (about 160 MB per replica, unauthenticated); an empty `POSTGRES_DSN` started the API; `grant.add` audited no-op changes; re-granting `api` revived old keys; `ip:port` hops collapsed every client into one bucket | Impossible logins refused before the limiter (test); empty DSN fails startup in `api` and `accessctl`; single-grant insert audited only when it changes a row; removing `api` revokes the user's keys (owner decision, test), and grant changes and key issuance lock the user row, with the grant re-checked after the lock, so a concurrent key request cannot slip past the revocation (test); hops with a port parsed, malformed chains logged (tests); contract asks clients to reconnect with jittered backoff |

Owner decisions recorded (reversible): removing the `api` grant revokes the user's keys; `X-Forwarded-For` hops with a port are accepted. Fail closed — streams close when access cannot be verified (two failed sweeps, about 3 s).

## Measured results

`make qa-access` after the code-review fixes (local, Intel i5-8500, 6 CPUs): 12/12 scenarios passed. Argon2id at the production parameters cost 129–135 ms per hash. A revocation closed the open stream on the second replica in 0.70–0.84 s; a frozen PostgreSQL closed it with 1011 in 2.4–3.0 s. The leak scan searched 61 issued secrets in all service, database (every statement and its parameters) and harness logs and found none. CI records the same evidence as the `stage-9-access` artifact.
