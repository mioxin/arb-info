-- qa-coverage only: engine-b logs in with its own role, so the acceptance
-- can cut exactly that engine off from PostgreSQL (ALTER ROLE ... NOLOGIN)
-- while engine-a keeps working. It is a member of arb_app and inherits its
-- privileges, so the audit rules of the partition store hold for it too.
\getenv engine_b_password POSTGRES_ENGINE_B_PASSWORD

CREATE ROLE arb_engine_b LOGIN PASSWORD :'engine_b_password' IN ROLE arb_app;
