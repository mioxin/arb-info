# Web workspace (stage 10, task #41)

`frontend/` is a static single-page application: React, react-query for requests, react-table for the live table, react-router with hash routes, plain CSS. It calls the API on its own origin with the session cookie. The API contract is in [docs/contracts/v1](../contracts/v1/README.md).

## Decisions

- **One origin.** An ingress sends `/v1` to the API and everything else to the static files. The `__Host-` cookie, the cross-origin check and the WebSocket origin check work unchanged; there is no CORS.
- **Hash routes.** The static server needs no fallback route, and an invitation (`#/register?invite=...`) stays in the fragment, which browsers never send. After a registration the address is replaced, so the token also leaves the history entry.
- **Secrets stay in page state.** A new key, invitation or binding link is shown once and is gone when the page is left. Nothing is written to `localStorage`, `sessionStorage` or IndexedDB. A logout, a 401, close code 4401 or another user in the same browser drops all cached data.
- **Decimals stay strings.** Money and percentages are shown as the API sent them. Sorting and filtering compare them exactly (`src/decimal.ts`), never as floating point.
- **Live table.** A stream starts from a snapshot and applies changes at consecutive cursors. A gap, a disconnect or no snapshot within 10 s reconnects with jittered backoff of at most 30 s. While the stream is not live, rows are marked out of date; expired rows disappear by the server's clock.
- **Silent connections.** A connection can die without a close event, and a quiet market sends no frames, so silence alone proves nothing. The page polls `/v1/clock` every 5 s with a timeout of 4 s. After three polls in a row without an answer (no response or a 5xx; a 429 is an answer) and 10 s without a frame, the stream is marked lost and reconnects: at most 20 s after the connection died. While frames arrive, a failing clock changes nothing. On a quiet stream one series of clock failures causes a single reconnect; if the new connection gets its snapshot, the clock is not used against it until it has answered again. In that state a second silent failure is not noticed, but rows still expire.
- **Refused upgrades.** Browsers hide the status of a refused WebSocket upgrade, so the client repeats the request over plain HTTP to tell a lost session (401) from too many open streams or requests (429) and from a full server or an outage (503). The next attempt waits for `Retry-After`, at most 60 s, and then for the random backoff, so that pages which were refused together do not return together.
- **Failures.** Reads are retried a few times and honour `Retry-After`. Changes are sent once and never repeated; their button waits until `Retry-After` has passed. The API's own reasons (409, unconfigured 503) are shown as they are. After every change, failed or not, its list is read again. When a create got no answer, the page says that the entry may exist and asks to check the list first.
- **Confirmations.** Changes that cannot be undone take a second click, including the removal of a grant: adding `api` or `channel` back restores neither the revoked keys nor the channel membership.

An admin cannot list another user's keys: the API has no such endpoint. Removing the `api` grant or disabling the user revokes them.

## Production ingress (stage 11)

The static server cannot set response headers, so the ingress must. The [Helm chart](../../deploy/helm/arb/templates/ingress.yaml) does this with a Traefik `Middleware`, for the page and the API. `make qa-channels` runs every scenario of the page behind the same headers, `make helm-check` compares the two files, and `make qa-k8s` checks the headers in the cluster.

- **`Content-Security-Policy`** allows scripts, styles and connections (including the WebSocket) from the own origin only. `frame-ancestors 'none'` keeps other sites from framing the page (clickjacking), so the older `X-Frame-Options` is not sent.
- **`X-Content-Type-Options: nosniff`**: a browser never guesses that an answer is a script.
- **`Referrer-Policy: same-origin`**: other sites do not learn addresses of the page.
- **`Strict-Transport-Security: max-age=2592000`** (HSTS): after a visit a browser opens the host over HTTPS only, for 30 days, on every port. It protects the session of a user who types the address without `https://` in a foreign network.
  - The price: when the certificate is invalid, nobody can continue past the warning. [RFC 6797, 11.2](https://www.rfc-editor.org/rfc/rfc6797#section-11.2) therefore advises server software to leave it off by default. That is meant for general software, whose user may not want HTTPS. This chart installs one application that works over HTTPS only (no route for plain HTTP, a `Secure` session cookie), on a host that the owner names in the values. 30 days instead of the usual year limit the damage.
  - `ingress.hstsSeconds: 0` takes it back: browsers forget the rule at their next visit with a valid certificate.
  - It covers this host only, without subdomains and without the preload lists of the browsers. Browsers ignore it for an IP address and after a certificate error.
- No `Permissions-Policy`: the page uses none of these functions, and its own code is the only code that could.

## Verification: `make qa-channels`

A disposable PostgreSQL, Redis and NATS stack, the real services on synthetic feeds, the Telegram double and the frontend image, behind Traefik on `https://127.0.0.1:<port>`. Traefik serves its generated certificate, so the browser applies its real rules to the Secure `__Host-` cookie and no server check is relaxed. Traefik uses the host network: the proxy and the API behind it then listen on the loopback interface only. Every venue has its own `market-data` process, so one venue can stop. The archive store is absent on purpose, and `market-data` logs its failed uploads.

Playwright (`qa/channels/browser`) checks:

1. **registration**: an operator's invitation opens one account; no request URL, storage or address keeps it; a second use is refused;
2. **filters and presets**: filters narrow the table; another preset or size replaces it; every shown value equals `GET /v1/signals` at the same revision, digit for digit;
3. **withdrawal**: when a venue stops, its rows go within the age limit plus the sweep, the others stay, and they return with the venue;
4. **keys**: a key created in the interface reads signals; after its revocation REST answers 401 and an open `wsclient` stream closes with 4401 within 5 s;
5. **binding**: only the private chat that sends the unused token is linked; a group message, a replayed or invented token and an account linked to another user are refused;

and further sorting by a decimal column, the limit on binding links, a skipped cursor, a lost and a silent connection, a create whose answer is lost, a change of user in one browser, rules and the delivery log (`unknown`, `sent`, an invalid rule), history paging, and the admin's invitations, grants, channel, members and account disabling. Reconnects, close codes and backoff also have unit tests with a fake WebSocket (`frontend/test`).

When the browser part passes, `cmd/channels-verify` runs the delivery fault scenarios on the same stack, with its own engine and notifier processes; see "Measured delivery faults" in `notifier.md`.

**Leak scan.** Every password, invitation, session, key and binding token of the run, the database passwords and the bot token are searched for in all service, proxy, database (every statement) and browser logs and evidence files, as text and in hex, together with anything shaped like a platform token. A file with a match is deleted and the run fails. The scan runs however the scenarios ended; if it cannot finish, all evidence files are deleted. The run also fails when the scan misses a planted secret or token, or when a kind of secret was never recorded. CI uploads nothing from a cancelled run, which may have stopped before its scan. Playwright records no trace, video or automatic screenshot; its failure descriptions stay in a private directory that is deleted. The Telegram double receives binding tokens as input and is not scanned beyond its log.

The evidence is in `.omo/evidence/qa-channels/`; CI keeps it as the `stage-10-channels` artifact.
