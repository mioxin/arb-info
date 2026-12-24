# 0013. Build the web page as static files with React

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

Users need a page with a live table, forms and administration.

## Options considered

The record names no alternative, and the reason was not recorded.

## Decision

The page is written in TypeScript with React and built with Vite into static files. A small HTTP server (BusyBox `httpd`) in its own image serves them as an unprivileged user. There is no server-side rendering, and the Go services do not serve the page.

[0053](0053-web-workspace.md) describes the libraries and rules of the finished page.

## Consequences

- Good: the page has no server code and holds no secret.
- Bad: the static server cannot set response headers. The ingress in front of it must set the security headers, which is open work (#90).

## Evidence

- Commit `c8f7901`, [frontend/package.json](../../frontend/package.json), [frontend/Dockerfile](../../frontend/Dockerfile), [web decision](../decisions/web.md).
