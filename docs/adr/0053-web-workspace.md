# 0053. Keep the web page simple: one origin, hash routes, plain CSS

- Status: Accepted, implemented
- Date: 2026-12-22

## Context

The static page of [0013](0013-static-react-frontend.md) grew into a workspace with a live table, history, keys, rules and administration.

## Options considered

- Normal paths as addresses. Not chosen: the static server would need a rule that sends every path to the same file.
- Hash routes, where the page is named after the `#`. Chosen.

The record names no alternatives to the libraries and to plain CSS.

## Decision

- An ingress sends `/v1` to the API and everything else to the static files, on one origin.
- `react-router` with hash routes, `@tanstack/react-query` for requests, `@tanstack/react-table` for the table, and plain CSS.
- An invitation is part of the address after the `#`. Browsers never send this part to a server.
- New secrets are shown once and kept only in the state of the page. Nothing is written to the storage of the browser.
- Money stays text. Sorting and filtering compare exact decimals.
- A read is repeated after a failure. A change is sent once and never repeated.

## Consequences

- Good: a logout or a change of user leaves no data in the browser.
- Bad: after a lost answer the user must check whether the entry exists.

## Evidence

- [Web decision](../decisions/web.md), [frontend/src/app.tsx](../../frontend/src/app.tsx), [frontend/package.json](../../frontend/package.json), `make qa-channels`, PR #83.
