-- Idempotent role provisioning, run by the PostgreSQL superuser before
-- every migration (psql -X -v ON_ERROR_STOP=1 -f provision-roles.sql), on
-- fresh and on existing databases. migrations/bootstrap/roles.sql creates
-- the base roles only at initdb; roles added later live here.
--
-- The passwords must reach neither the statement log, the duration log nor
-- the error log, even on a server that logs every statement or every
-- duration: all are switched off for this session before a password is
-- interpolated.
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_duration_sample = -1;
SET log_min_error_statement = 'panic';
-- psql's own error output must not quote the failing statement either.
\set VERBOSITY terse
\set SHOW_CONTEXT never

-- An unset variable counts as empty. Nothing changes before all are checked.
\set api_password ''
\set notifier_password ''
\set operator_password ''
\getenv api_password POSTGRES_API_PASSWORD
\getenv notifier_password POSTGRES_NOTIFIER_PASSWORD
\getenv operator_password POSTGRES_OPERATOR_PASSWORD
SELECT :'api_password' = '' AS api_password_empty,
    :'notifier_password' = '' AS notifier_password_empty,
    :'operator_password' = '' AS operator_password_empty \gset
\if :api_password_empty
DO $$ BEGIN RAISE EXCEPTION 'POSTGRES_API_PASSWORD is not set'; END $$;
\endif
\if :notifier_password_empty
DO $$ BEGIN RAISE EXCEPTION 'POSTGRES_NOTIFIER_PASSWORD is not set'; END $$;
\endif
\if :operator_password_empty
DO $$ BEGIN RAISE EXCEPTION 'POSTGRES_OPERATOR_PASSWORD is not set'; END $$;
\endif

-- What each role is for and may do: db/privileges.md. The migrations grant
-- the rights on tables.
SELECT format('CREATE ROLE %I', role)
FROM unnest(ARRAY['arb_api', 'arb_notifier', 'arb_operator']) AS role
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = role) \gexec
GRANT CONNECT ON DATABASE arb TO arb_api, arb_notifier, arb_operator;
ALTER ROLE arb_api LOGIN PASSWORD :'api_password';
ALTER ROLE arb_notifier LOGIN PASSWORD :'notifier_password';
ALTER ROLE arb_operator LOGIN PASSWORD :'operator_password';
-- A frozen notifier must not hold the consumer's offset row lock, or a
-- statement, past the next leader's takeover (role defaults cover every
-- client of the role).
ALTER ROLE arb_notifier SET idle_in_transaction_session_timeout = '5s';
ALTER ROLE arb_notifier SET statement_timeout = '5s';
