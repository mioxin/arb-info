-- Runs once, when the database is created. Every later role and its rights
-- come from deploy/compose/provision-roles.sql and the migrations.
--
-- The passwords must not reach the server log, whatever the server logs
-- (the same settings as in provision-roles.sql).
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_duration_sample = -1;
SET log_min_error_statement = 'panic';
\set VERBOSITY terse
\set SHOW_CONTEXT never

\getenv migrate_password POSTGRES_MIGRATE_PASSWORD
\getenv app_password POSTGRES_APP_PASSWORD

BEGIN;
CREATE ROLE arb_migrate LOGIN PASSWORD :'migrate_password';
CREATE ROLE arb_app LOGIN PASSWORD :'app_password';

REVOKE ALL ON DATABASE arb FROM PUBLIC;
REVOKE CONNECT ON DATABASE postgres, template1 FROM PUBLIC;
GRANT CONNECT, CREATE ON DATABASE arb TO arb_migrate;
GRANT CONNECT ON DATABASE arb TO arb_app;
GRANT CREATE ON SCHEMA public TO arb_migrate;
COMMIT;
