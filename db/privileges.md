# Database owners and rights

Every table has one owning service, and every program logs in with the role of its service. PostgreSQL enforces the rights below. This file is the only list: `db/privileges_test.go` reads the tables of this page, connects as every role and fails on any difference, also on a table, sequence, function or login role that is missing here.

To add a table, grant the rights in its migration and add a row here. A new table is closed to every role until then.

## Roles

| Role | Service | Programs |
| --- | --- | --- |
| `arb_app` | engine | `arbitrage-engine` |
| `arb_api` | api | `api`, `accessctl` |
| `arb_notifier` | notifier | `notifier` |
| `arb_operator` | operator | `partitionctl` |

- `arb_app` is a historical name: before migration 00009 the engine, the API and the operator tools shared it.
- `accessctl` shares the role of the API because everything it does, the API must be able to do as well.
- `arb_migrate` runs the migrations and owns the schema. `arb` is the superuser, for role provisioning only. No program uses either.

## Tables

A right with columns in parentheses holds for these columns only. `-` means no right. A role other than the owner needs a reason.

| Table | Owner | `arb_app` | `arb_api` | `arb_notifier` | `arb_operator` | Why a role other than the owner has rights |
| --- | --- | --- | --- | --- | --- | --- |
| `arb.signal_events` | engine | SELECT, INSERT, DELETE | SELECT | - | - | The API serves the signal history |
| `arb.signal_episodes` | engine | SELECT, INSERT, UPDATE, DELETE | SELECT | - | - | The API filters the signal history by view |
| `arb.signal_history_gaps` | engine | SELECT, INSERT, DELETE | - | - | - | |
| `arb.signal_consumer_offsets` | engine | SELECT, INSERT, UPDATE | - | - | - | |
| `arb.signal_partition_epochs` | engine | SELECT, INSERT, UPDATE | - | - | - | |
| `arb.engine_sessions` | engine | SELECT, INSERT, UPDATE, DELETE | - | - | SELECT | A handover checks that the target engine is alive |
| `arb.partition_assignments` | engine | SELECT, INSERT (partition, owner, epoch), UPDATE (session, previous_session, epoch, updated_at) | - | - | SELECT, UPDATE (owner, session, previous_session, epoch, updated_at) | **Second writer:** only an operator may change the owner of a partition |
| `arb.partition_handovers` | operator | - | - | - | INSERT (partition, action, from_owner, to_owner, epoch, forced) | |
| `arb.users` | api | - | SELECT, INSERT, UPDATE | SELECT (user_id, username, disabled_at) | - | The notifier checks that a user is enabled in the statement that sends or binds |
| `arb.grants` | api | - | SELECT, INSERT, DELETE | SELECT | - | The notifier checks the `bot` and `channel` grants in the same statements |
| `arb.invitations` | api | - | SELECT, INSERT, UPDATE, DELETE | - | - | |
| `arb.sessions` | api | - | SELECT, INSERT, UPDATE, DELETE | - | - | |
| `arb.api_keys` | api | - | SELECT, INSERT, UPDATE, DELETE | - | - | |
| `arb.user_settings` | api | - | SELECT, INSERT, UPDATE | - | - | |
| `arb.access_audit` | api | - | SELECT, INSERT | - | - | **Second writer:** the notifier adds rows about its own actions, only through `arb.record_notifier_audit` |
| `arb.telegram_binding_tokens` | api | - | SELECT, INSERT, DELETE | SELECT, UPDATE (consumed_at) | - | **Second writer:** the notifier redeems a token when the user starts the bot |
| `arb.notify_rules` | api | - | SELECT, INSERT, UPDATE, DELETE | SELECT | - | The notifier evaluates the rules |
| `arb.telegram_bindings` | notifier | - | SELECT, UPDATE (state, updated_at) | SELECT, INSERT, UPDATE | - | **Second writer:** a user ends the binding in the API |
| `arb.telegram_settings` | notifier | - | SELECT, UPDATE (channel_chat_id, updated_by, updated_at) | SELECT, UPDATE (channel_title, rights, rights_ok, rights_error, rights_checked_at, sender_state, sender_error, sender_checked_at) | - | **Second writer:** an admin chooses the channel in the API |
| `arb.channel_memberships` | notifier | - | SELECT, INSERT (user_id, telegram_user_id) | SELECT, UPDATE, DELETE | - | **Second writer:** a user asks to join the channel in the API |
| `arb.notify_deliveries` | notifier | - | SELECT | SELECT, INSERT, UPDATE, DELETE | - | The API shows the delivery log |
| `arb.notify_rule_state` | notifier | - | - | SELECT, INSERT, UPDATE, DELETE | - | |
| `arb.notify_consumer_offset` | notifier | - | - | SELECT, INSERT, UPDATE | - | |
| `arb.notify_partition_epochs` | notifier | - | - | SELECT, INSERT, UPDATE | - | |
| `arb.notify_stream_gaps` | notifier | - | - | SELECT, INSERT, DELETE | - | |
| `public.goose_db_version` | migrations | - | - | - | - | |

What the rights do not cover:

- PostgreSQL does not know which engine instance a connection belongs to, and claiming and releasing need the session and the epoch. A taken-over engine can therefore do this to **any** partition in `arb.partition_assignments`:
  - clear or replace the session;
  - set the epoch to any value from 1 to 999999999999999, also below the current one. Only the queries keep it increasing, not the database;
  - choose the owner of a partition that has no row yet. A later start with the right partitions file does not change that owner, it only reports the difference.
- It can also write a heartbeat for any instance, so a handover without `-force` may accept a target that does not run.
- It cannot change the owner of an existing row, delete a row, or write to `arb.partition_handovers`.
- `arb.partition_handovers.recorded_by` cannot be set by the operator; it is always the login role.

Repair, with the login `arb_operator`:

- **Epoch at the maximum.** Nothing can raise it further, so claims, `partitionctl bump` and `partitionctl handover` all fail with SQLSTATE 23514 (`partition_assignments_epoch_check`). Lower it, then bump. The bump sets the epoch to the clock, frees the session and writes the audit row:

  ```sql
  UPDATE arb.partition_assignments SET epoch = 1 WHERE partition = '<partition>';
  ```

  ```sh
  partitionctl bump <partition>
  ```

- **Epoch too low.** `partitionctl bump <partition>` is enough.
- **Wrong owner of a new row.** `partitionctl handover <partition> <wrong owner> <right owner>`.

This repairs the assignment only. The history, the projection and the notifier each remember the highest epoch that a marker in the stream gave them, and drop messages of a lower one. If the engine also published a marker with a too high epoch, they drop the partition until their stored epochs are reset as well.

## Sequences

Identity columns need no right on their sequence; `serial` columns need USAGE.

| Sequence | Owner | `arb_app` | `arb_api` | `arb_notifier` | `arb_operator` | Why a role other than the owner has rights |
| --- | --- | --- | --- | --- | --- | --- |
| `arb.signal_history_gaps_id_seq` | engine | USAGE | - | - | - | |
| `arb.partition_handovers_id_seq` | operator | - | - | - | USAGE | |
| `arb.access_audit_audit_id_seq` | api | - | - | - | - | |
| `arb.channel_memberships_membership_id_seq` | notifier | - | - | - | - | |
| `arb.notify_deliveries_delivery_id_seq` | notifier | - | - | - | - | |
| `arb.notify_stream_gaps_id_seq` | notifier | - | - | - | - | |
| `public.goose_db_version_id_seq` | migrations | - | - | - | - | |

## Functions

| Function | Owner | `arb_app` | `arb_api` | `arb_notifier` | `arb_operator` | Why a role other than the owner has rights |
| --- | --- | --- | --- | --- | --- | --- |
| `arb.record_notifier_audit(text,text,jsonb)` | api | - | - | EXECUTE | - | **Second writer** of `arb.access_audit`: the function accepts only the notifier's own actions, derives the actor from the action and limits the detail to 2048 bytes |
