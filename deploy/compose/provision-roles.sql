-- Idempotent role provisioning, run by the PostgreSQL superuser before
-- every migration (psql -X -v ON_ERROR_STOP=1 -f provision-roles.sql), on
-- fresh and on existing databases. migrations/bootstrap/roles.sql creates
-- the base roles only at initdb; roles added later live here.
--
-- The password must reach neither the statement log, the duration log nor
-- the error log, even on a server that logs every statement or every
-- duration: all are switched off for this session before the password is
-- interpolated.
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_duration_sample = -1;
SET log_min_error_statement = 'panic';
-- psql's own error output must not quote the failing statement either.
\set VERBOSITY terse
\set SHOW_CONTEXT never

\getenv notifier_password POSTGRES_NOTIFIER_PASSWORD
\if :{?notifier_password}
SELECT :'notifier_password' = '' AS notifier_password_empty \gset
\else
\set notifier_password_empty true
\endif
\if :notifier_password_empty
DO $$ BEGIN RAISE EXCEPTION 'POSTGRES_NOTIFIER_PASSWORD is not set'; END $$;
\endif

-- arb_notifier: the notifier process (docs/contracts/v1/README.md,
-- "Notifier"); its table grants are in migrations/00007_notify.sql.
SELECT 'CREATE ROLE arb_notifier'
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'arb_notifier') \gexec
ALTER ROLE arb_notifier LOGIN PASSWORD :'notifier_password';
-- A frozen notifier must not hold the consumer's offset row lock, or a
-- statement, past the next leader's takeover (role defaults cover every
-- client of the role).
ALTER ROLE arb_notifier SET idle_in_transaction_session_timeout = '5s';
ALTER ROLE arb_notifier SET statement_timeout = '5s';
GRANT CONNECT ON DATABASE arb TO arb_notifier;
