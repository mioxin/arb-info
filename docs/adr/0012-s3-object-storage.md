# 0012. Store archive files behind the S3 API

- Status: Accepted, implemented
- Date: 2026-12-01

## Context

The book archive ([0037](0037-replayable-book-archive.md)) consists of many compressed files that are written once, read rarely and deleted after a day.

## Options considered

The record names no alternative store. It gives reasons for the client library: the official SDK was already used by the readiness check and works with any S3 service.

## Decision

The archive uses the S3 API through `aws-sdk-go-v2` with path-style addresses. The local stack runs SeaweedFS with the bucket `arb-archive`. The archive settings (`ARCHIVE_S3_*`) are separate from the general readiness check (`S3_*`).

## Consequences

- Good: another S3 service can be used without a change in the code.
- Bad: a product for production is not chosen.

## Evidence

- [Archive decision, "Libraries"](../decisions/archive.md), [internal/archive/store.go](../../internal/archive/store.go), [compose.yaml](../../compose.yaml).
