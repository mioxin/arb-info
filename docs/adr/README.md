# Architecture decision records

An architecture decision record (ADR) describes one decision: the problem, the options, the choice and what follows from it. These records were written on 2026-12-24 from the design documents, pull requests, issues and code. Longer descriptions stay in [docs/decisions](../decisions).

- **Number and date.** Records are numbered by the date of the decision, which is its first dated public trace. Several records can come from one document.
- **Status.** *Accepted, implemented*; *Accepted, not implemented yet* with the issue; *Superseded by* a newer record; *Proposed*.
- **Reasons.** If no reason was recorded, the record says so. A reconstruction from the code or a measurement is marked as such.
- **Changes.** A decision that changes gets a new record. The old one stays and names its successor. New records start from the [template](template.md) and take the next number.

## Index

| No. | Decision | Date | Status |
| --- | --- | --- | --- |
| [0001](0001-analytics-only.md) | Provide analytics only, never trade | 2026-11-30 | Implemented |
| [0002](0002-synthetic-data-until-admission.md) | Use synthetic data until a venue is admitted | 2026-11-30 | Implemented |
| [0003](0003-verified-asset-identity.md) | Compare assets by verified identity, not by symbol | 2026-11-30 | Implemented for synthetic assets |
| [0004](0004-versioned-json-contracts.md) | Describe all interfaces as versioned JSON contracts | 2026-12-01 | Implemented |
| [0005](0005-freshness-limits.md) | Limit the age of each leg and the time between legs | 2026-12-01 | Implemented |
| [0006](0006-signal-episodes-and-revisions.md) | Model a signal as an episode with revisions | 2026-12-01 | Implemented |
| [0007](0007-prefunded-taker-model.md) | Estimate pre-funded taker trades and never guess a cost | 2026-12-01 | Implemented |
| [0008](0008-go-and-four-services.md) | Write four Go services in one module | 2026-12-01 | Implemented |
| [0009](0009-nats-core-and-jetstream.md) | Send books over NATS Core and signals over JetStream | 2026-12-01 | Implemented |
| [0010](0010-postgresql-without-time-series-extension.md) | Use plain PostgreSQL for structured data | 2026-12-01 | Implemented |
| [0011](0011-victoriametrics-for-market-series.md) | Keep per-second market series in VictoriaMetrics | 2026-12-01 | Implemented. On Kubernetes for market series only |
| [0012](0012-s3-object-storage.md) | Store archive files behind the S3 API | 2026-12-01 | Implemented |
| [0013](0013-static-react-frontend.md) | Build the web page as static files with React | 2026-12-01 | Implemented |
| [0014](0014-goose-migrations-with-own-role.md) | Change the schema only by numbered migrations under a separate role | 2026-12-01 | Implemented |
| [0015](0015-scratch-images.md) | Ship services as static binaries in empty images | 2026-12-01 | Implemented |
| [0016](0016-qa-with-real-processes.md) | Accept the system with real processes and disposable stores | 2026-12-02 | Implemented |
| [0017](0017-liveness-and-readiness.md) | Separate liveness from readiness and leave optional stores out | 2026-12-04 | Implemented |
| [0018](0018-native-exchange-adapters.md) | Write native exchange adapters instead of using CCXT | 2026-12-07 | Implemented for recorded messages |
| [0019](0019-books-fail-closed.md) | Block a book after any doubt until a new snapshot | 2026-12-07 | Implemented |
| [0020](0020-vulnerability-exceptions.md) | Allow vulnerabilities only by exact, expiring exceptions | 2026-12-07 | Implemented |
| [0021](0021-exact-decimal-arithmetic.md) | Calculate money in exact decimals | 2026-12-08 | Implemented |
| [0022](0022-deterministic-engine.md) | Keep the calculation deterministic and free of I/O | 2026-12-08 | Implemented |
| [0023](0023-sqlc-and-pgx.md) | Generate database code from SQL with sqlc | 2026-12-14 | Implemented |
| [0024](0024-topology-files.md) | Describe markets, presets and fees in one strict file | 2026-12-14 | Implemented |
| [0025](0025-volatile-redis-projection.md) | Keep the current signals in a Redis that forgets | 2026-12-14 | Implemented |
| [0026](0026-stored-stream-offset.md) | Store the stream position together with the effect | 2026-12-14 | Implemented |
| [0027](0027-publisher-drops-oldest.md) | Drop the oldest signal change when the broker is slow | 2026-12-14 | Implemented |
| [0028](0028-material-history.md) | Store only material changes of a signal | 2026-12-14 | Implemented |
| [0029](0029-history-for-30-days.md) | Keep detailed signal history for 30 days | 2026-12-14 | Superseded by 0062 |
| [0030](0030-api-mirrors-and-resync.md) | Let every API replica mirror the projection | 2026-12-14 | Implemented |
| [0031](0031-invitations-roles-grants.md) | Admit users by invitation, with roles and separate grants | 2026-12-14 | Implemented |
| [0032](0032-sessions-and-api-keys.md) | Use random sessions and API keys and store only their hashes | 2026-12-14 | Implemented |
| [0033](0033-argon2id.md) | Hash passwords with Argon2id | 2026-12-14 | Implemented |
| [0034](0034-same-origin-requests.md) | Accept browser requests only from the own origin | 2026-12-14 | Implemented |
| [0035](0035-stream-revocation-fails-closed.md) | Close open streams when access ends or cannot be checked | 2026-12-14 | Implemented |
| [0036](0036-login-limits.md) | Limit failed logins per client, never lock an account | 2026-12-14 | Implemented |
| [0037](0037-replayable-book-archive.md) | Archive raw book messages so that any moment can be replayed | 2026-12-14 | Implemented |
| [0038](0038-synthetic-feeds.md) | Drive the live code path with a generated feed | 2026-12-15 | Implemented |
| [0039](0039-reducer-seam-and-formats.md) | Put every venue behind one interface with its own archive format | 2026-12-15 | Implemented |
| [0040](0040-static-partitions.md) | Assign assets to engines statically and move them by hand | 2026-12-15 | Implemented |
| [0041](0041-epoch-fence.md) | Fence old engines at the consumers with epoch markers | 2026-12-15 | Implemented |
| [0042](0042-ownership-grace.md) | Stop an engine that cannot confirm its ownership | 2026-12-15 | Implemented |
| [0043](0043-one-consumer-host.md) | Run history and the projection in one engine process | 2026-12-15 | Implemented |
| [0044](0044-notifier-single-leader.md) | Run the notifier as its own consumer with one leader | 2026-12-15 | Implemented |
| [0045](0045-delivery-outbox.md) | Send alerts from a PostgreSQL outbox and never repeat an unknown result | 2026-12-15 | Implemented |
| [0046](0046-rules-use-engine-results.md) | Compare alert rules with the results of the engine | 2026-12-15 | Implemented |
| [0047](0047-notifier-database-role.md) | Give the notifier its own database role | 2026-12-15 | Implemented |
| [0048](0048-telegram-binding-link.md) | Bind a Telegram account by a one-time link | 2026-12-15 | Implemented |
| [0049](0049-one-shared-channel.md) | Use one private channel and approve each member | 2026-12-15 | Implemented |
| [0050](0050-telegram-double.md) | Test against a Telegram double and keep the live run optional | 2026-12-15 | Implemented |
| [0051](0051-telegram-client-and-polling.md) | Use go-telegram/bot with long polling | 2026-12-21 | Implemented |
| [0052](0052-local-ci.md) | Run the pull request checks locally with one command | 2026-12-21 | Implemented |
| [0053](0053-web-workspace.md) | Keep the web page simple: one origin, hash routes, plain CSS | 2026-12-22 | Implemented |
| [0054](0054-browser-stream-liveness.md) | Let the browser detect a silent connection by asking for the time | 2026-12-22 | Implemented |
| [0055](0055-api-never-calls-telegram.md) | Let only the notifier talk to Telegram | 2026-12-22 | Implemented |
| [0056](0056-history-paging.md) | Page through history with a cursor and separate connections | 2026-12-22 | Implemented |
| [0057](0057-load-profile.md) | Fix the load and the pass rules before measuring | 2026-12-23 | Implemented, without the 24-hour run |
| [0058](0058-recovery-targets.md) | Restore PostgreSQL only, within 4 hours and with at most 1 hour of loss | 2026-12-23 | Not implemented yet (#47) |
| [0059](0059-accept-two-updates-per-second.md) | Accept 2 updates per second and postpone faster processing | 2026-12-24 | Implemented by 0060 |
| [0060](0060-latest-state-slots.md) | Keep only the latest book of each market at the engine input | 2026-12-24 | Implemented |
| [0061](0061-real-prices-by-snapshots.md) | Read the first real prices by periodic snapshots | 2026-12-24 | Not implemented yet (#96) |
| [0062](0062-history-for-7-days.md) | Keep detailed signal history for 7 days | 2026-12-24 | Implemented |
| [0063](0063-direct-postgresql-with-roles.md) | Connect services to PostgreSQL directly, with one role each | 2026-12-24 | Implemented |
| [0064](0064-helm-charts.md) | Deploy to Kubernetes with Helm charts | 2026-12-24 | Implemented |
| [0065](0065-nats-user-per-service.md) | Give each service its own NATS user | 2026-12-29 | Implemented |
| [0066](0066-outgoing-connections.md) | Refuse outgoing connections that a pod does not need | 2026-12-29 | Implemented |
| [0067](0067-request-and-stream-limits.md) | Limit requests per user and streams per replica | 2026-12-29 | Implemented |

Every record in this index is accepted, except the superseded one.
