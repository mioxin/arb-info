#!/usr/bin/env bash
# Prints the SQL that gives the roles arb, arb_migrate and arb_app the
# passwords of a directory that deploy/compose/init-credentials.sh created. The
# database reads these three only when it is created; the job provision-roles
# sets the others. It contacts no server; the caller chooses one, see "Change
# the passwords" in README.md.
set -euo pipefail
file=${1:?usage: password-sql.sh CREDENTIALS_DIR}/postgres.env
[[ ! -t 1 ]] || { echo "password-sql.sh: the output holds secrets; pipe it to psql" >&2; exit 1; }

sql=$(sed -nE "
    s/^POSTGRES_PASSWORD=([0-9a-f]+)\$/ALTER ROLE arb PASSWORD '\1';/p
    s/^POSTGRES_MIGRATE_PASSWORD=([0-9a-f]+)\$/ALTER ROLE arb_migrate PASSWORD '\1';/p
    s/^POSTGRES_APP_PASSWORD=([0-9a-f]+)\$/ALTER ROLE arb_app PASSWORD '\1';/p" "$file")
[[ $(wc -l <<< "$sql") == 3 ]] || { echo "password-sql.sh: $file does not hold the three passwords" >&2; exit 1; }
# Neither the server log nor an error of psql may show the passwords, as in
# provision-roles.sql.
cat <<END
\\set VERBOSITY terse
\\set SHOW_CONTEXT never
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_duration_sample = -1;
SET log_min_error_statement = 'panic';
BEGIN;
$sql
COMMIT;
END
