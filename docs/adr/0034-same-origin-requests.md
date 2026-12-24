# 0034. Accept browser requests only from the own origin

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

A browser sends the session cookie by itself. Another website could therefore try to send a request in the name of a user who is logged in.

## Options considered

- Rely on the `SameSite` attribute of the cookie. Rejected: it does not separate two subdomains of one site.
- A secret token in every form. Not chosen: the check of the standard library needs no such token.
- `http.CrossOriginProtection` of the Go standard library. Chosen.

## Decision

- Every changing request, including login and logout, is refused if the browser says that it comes from another origin.
- A WebSocket is accepted only from the own host. Credentials are never accepted in the address.
- The page and the API share one origin behind the ingress. There is no CORS.

## Consequences

- Good: one check covers all routes and needs no work in the page.
- Bad: a web page on another domain cannot use the API directly. Programs with an API key can.

## Evidence

- [Access decision, "CSRF and origins"](../decisions/access.md), finding 2 in issue #35.
- `Handler` in [internal/access/http.go](../../internal/access/http.go), PR #64.
