# 0038. Drive the live code path with a generated feed

- Status: Accepted, implemented
- Date: 2026-12-15

## Context

No venue is admitted ([0002](0002-synthetic-data-until-admission.md)), but collection, archive and calculation must run as a whole.

## Options considered

- Wait for a real feed. Not possible without an admitted venue.
- A generator inside `market-data` behind the same interface that a real adapter will use. Chosen.

## Decision

- The generator writes messages in the wire format of each venue. They pass through the same decoder, book and archive as real messages would.
- The sequence follows from a seed and the configuration. It contains duplicates, gaps and new connections on purpose.
- The generator keeps its own true book, apart from the code under test. In tests it writes this book to a control file, and the replay is compared with it.

## Consequences

- Good: faults that are rare in reality occur in every test run.
- Bad: the generator knows only the faults that somebody thought of. It says nothing about real prices, clocks or message rates.

## Evidence

- [Archive decision, "Synthetic feed"](../decisions/archive.md), [internal/marketdata/synthetic](../../internal/marketdata/synthetic), [deploy/feeds/demo.json](../../deploy/feeds/demo.json), PR #63.
