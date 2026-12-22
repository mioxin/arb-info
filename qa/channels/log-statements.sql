-- Runs after the roles exist, so that the server started after initdb logs
-- every statement and its parameters for the leak scan. The bootstrap that
-- sets the role passwords is not logged.
ALTER SYSTEM SET log_statement = 'all';
