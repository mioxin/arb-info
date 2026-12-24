# 0037. Archive raw book messages so that any moment can be replayed

- Status: Accepted, implemented
- Date: 2026-12-14

## Context

A signal is only as good as the books behind it. To check a result later, the exact book of a past moment must be built again, and a hole in the archive must be visible.

## Options considered

- Segments that hold only a part of the book's state and have no running number. This was the first draft. The design review rejected it: a replay from the start was impossible, and a deleted segment would go unnoticed.
- Complete segments with a running number. Chosen.
- `gzip` from the standard library. Not chosen: `zstd` packs repeated JSON better and faster.
- A chain of hashes over all segments. Not adopted: it protects against deliberate replacement, which is outside the threat model of a private store.

## Decision

- `market-data` stores the raw messages of each market in compressed segments of 60 seconds. A segment starts with the complete state of the book, so it can be read alone.
- A manifest next to each segment holds its number, time range and SHA-256 value. Losses are listed as intervals.
- `l2-replay` builds the book of a given moment with the same code as the live path. If it cannot be exact, it says why and when exact data starts again.
- Segments are kept for 24 hours. The live path never waits for the store.

## Consequences

- Good: a missing or damaged segment is reported and never hidden.
- Bad: a crash loses the open segment. After a day only the levels inside stored signals remain.
- Bad: changing the format of the saved book needs a new format name and support for the old one for a day.

## Evidence

- [Archive decision](../decisions/archive.md), issue #26.
- [internal/archive](../../internal/archive), [cmd/l2-replay](../../cmd/l2-replay), `make qa-replay`, PR #63.
