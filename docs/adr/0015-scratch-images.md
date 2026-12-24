# 0015. Ship services as static binaries in empty images

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

Each service is one Go program and needs no other file from an operating system.

## Options considered

The record names no alternative, and the reason was not recorded.

## Decision

The binaries are built outside the image with `CGO_ENABLED=0` and copied into an image built `FROM scratch`. One Dockerfile serves all four services. They run as user 65532. The program itself has the commands `health` and `ready` for container probes, because the image has no shell.

## Consequences

- Good: the image contains no system packages that could have vulnerabilities.
- Bad: there is no shell for debugging inside a container.
- Bad: there are no root certificates. A service that calls an HTTPS address needs a mounted bundle.

## Evidence

- [Dockerfile](../../Dockerfile), [build instructions](../build.md), [internal/service/service.go](../../internal/service/service.go).
