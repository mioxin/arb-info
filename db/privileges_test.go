// Package db_test compares db/privileges.md, the list of table owners and
// role rights, with a migrated PostgreSQL.
package db_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// roleDSN names the variable with the login of each role. The database is a
// disposable, migrated one; without any of the variables the database tests
// skip, and with only some of them they fail.
var roleDSN = map[string]string{
	"arb_app":      "ARB_TEST_ENGINE_DSN",
	"arb_api":      "ARB_TEST_API_DSN",
	"arb_notifier": "ARB_TEST_NOTIFIER_DSN",
	"arb_operator": "ARB_TEST_OPERATOR_DSN",
}

const adminDSN = "ARB_TEST_POSTGRES_ADMIN_DSN"

// migrationsOwner marks objects of the migration tool, not of a service.
const migrationsOwner = "migrations"

// entry is the list's row of one table, sequence or function.
type entry struct {
	owner  string
	rights map[string][]string // by role, sorted: "SELECT", "UPDATE(state)"
	reason string
}

type list struct {
	service map[string]string           // by role
	objects map[string]map[string]entry // by section and object name
}

var right = regexp.MustCompile(`^([A-Z]+)(?: \(([a-z_, ]+)\))?(?:, |$)`)

func parseRights(cell string) ([]string, error) {
	if cell == "-" {
		return nil, nil
	}
	var out []string
	for rest := cell; rest != ""; {
		m := right.FindStringSubmatch(rest)
		if m == nil {
			return nil, fmt.Errorf("cannot read the rights %q", cell)
		}
		rest = rest[len(m[0]):]
		if m[2] == "" {
			out = append(out, m[1])
			continue
		}
		for column := range strings.SplitSeq(m[2], ", ") {
			out = append(out, m[1]+"("+column+")")
		}
	}
	slices.Sort(out)
	return out, nil
}

// readList parses the Markdown tables of privileges.md.
func readList(t *testing.T) list {
	t.Helper()
	raw, err := os.ReadFile("privileges.md")
	if err != nil {
		t.Fatal(err)
	}
	l := list{service: map[string]string{}, objects: map[string]map[string]entry{}}
	var section string
	var header []string
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if title, ok := strings.CutPrefix(line, "## "); ok {
			section, header = title, nil
		}
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "| ---") {
			continue
		}
		cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if header == nil {
			header = cells
			continue
		}
		if len(cells) != len(header) {
			t.Fatalf("%s: row with %d cells, want %d: %s", section, len(cells), len(header), line)
		}
		name := strings.Trim(cells[0], "`")
		if section == "Roles" {
			l.service[name] = cells[1]
			continue
		}
		last := len(cells) - 1
		e := entry{owner: cells[1], rights: map[string][]string{}, reason: cells[last]}
		for i := 2; i < last; i++ {
			role := strings.Trim(header[i], "`")
			if e.rights[role], err = parseRights(cells[i]); err != nil {
				t.Fatalf("%s, %s: %v", name, role, err)
			}
		}
		if l.objects[section] == nil {
			l.objects[section] = map[string]entry{}
		}
		if _, ok := l.objects[section][name]; ok {
			t.Fatalf("%s is listed twice", name)
		}
		l.objects[section][name] = e
	}
	return l
}

// TestListIsComplete checks the list itself: every role has a login for the
// tests, every object one known owner and one column per role, and every
// right of another role a reason.
func TestListIsComplete(t *testing.T) {
	l := readList(t)
	if got, want := sortedKeys(l.service), sortedKeys(roleDSN); !slices.Equal(got, want) {
		t.Fatalf("listed roles %v, tested roles %v", got, want)
	}
	services := slices.Collect(maps.Values(l.service))
	for _, section := range []string{"Tables", "Sequences", "Functions"} {
		if len(l.objects[section]) == 0 {
			t.Errorf("no rows in section %s", section)
		}
		for name, e := range l.objects[section] {
			if e.owner != migrationsOwner && !slices.Contains(services, e.owner) {
				t.Errorf("%s: unknown owner %q", name, e.owner)
			}
			if got := sortedKeys(e.rights); !slices.Equal(got, sortedKeys(l.service)) {
				t.Errorf("%s: columns for the roles %v", name, got)
			}
			for role, rights := range e.rights {
				if len(rights) > 0 && l.service[role] != e.owner && e.reason == "" {
					t.Errorf("%s: %s has rights but does not own it, and no reason is given", name, role)
				}
			}
		}
	}
}

// connections opens one pool per role, each logged in as that role.
func connections(t *testing.T) map[string]*pgxpool.Pool {
	t.Helper()
	pools := map[string]*pgxpool.Pool{}
	var missing []string
	for role, name := range roleDSN {
		dsn := os.Getenv(name)
		if dsn == "" {
			missing = append(missing, name)
			continue
		}
		pools[role] = connect(t, dsn, role)
	}
	if len(missing) == len(roleDSN) {
		t.Skip("no ARB_TEST_*_DSN set")
	}
	if len(missing) > 0 {
		t.Fatalf("not set: %v; the test needs every role", missing)
	}
	return pools
}

func connect(t *testing.T, dsn, role string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("%s: invalid DSN", role)
	}
	t.Cleanup(pool.Close)
	var user string
	if err := pool.QueryRow(t.Context(), `SELECT session_user`).Scan(&user); err != nil {
		t.Fatalf("connect as %s: %v", role, err)
	}
	if user != role {
		t.Fatalf("logged in as %s, want %s", user, role)
	}
	return pool
}

func admin(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(adminDSN)
	if dsn == "" {
		t.Fatalf("%s is not set", adminDSN)
	}
	return connect(t, dsn, "arb")
}

// actualRights are the rights of the connected role on every object outside
// the system schemas, whichever way it got them: directly, through PUBLIC or
// a membership, or as owner. A right on columns is reported per column, but
// only where the role lacks it on the whole table.
var actualRights = map[string]string{
	"Tables": `
		SELECT format('%s.%s', n.nspname, c.relname), coalesce(array_agg(
			CASE WHEN a.attname IS NULL THEN p.priv ELSE format('%s(%s)', p.priv, a.attname) END ORDER BY p.priv, a.attname)
			FILTER (WHERE CASE WHEN a.attname IS NULL THEN has_table_privilege(c.oid, p.priv)
				ELSE has_column_privilege(c.oid, a.attnum, p.priv) END), '{}')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE', 'REFERENCES', 'TRIGGER', 'MAINTAIN']) AS p(priv)
		LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			AND p.priv IN ('SELECT', 'INSERT', 'UPDATE', 'REFERENCES') AND NOT has_table_privilege(c.oid, p.priv)
		WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f')
			AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'
		GROUP BY c.oid, n.nspname, c.relname`,
	"Sequences": `
		SELECT format('%s.%s', n.nspname, c.relname), coalesce(array_agg(p.priv)
			FILTER (WHERE has_sequence_privilege(c.oid, p.priv)), '{}')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN unnest(ARRAY['USAGE', 'SELECT', 'UPDATE']) AS p(priv)
		WHERE c.relkind = 'S' AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'
		GROUP BY c.oid, n.nspname, c.relname`,
	"Functions": `
		SELECT p.oid::regprocedure::text,
			CASE WHEN has_function_privilege(p.oid, 'EXECUTE') THEN ARRAY['EXECUTE'] ELSE '{}' END
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'`,
}

// TestRightsMatchTheList connects as every role and compares its rights on
// every table, sequence and function with the list, in both directions.
func TestRightsMatchTheList(t *testing.T) {
	l := readList(t)
	for role, pool := range connections(t) {
		for section, query := range actualRights {
			t.Run(role+"/"+section, func(t *testing.T) {
				rows, err := pool.Query(t.Context(), query)
				if err != nil {
					t.Fatal(err)
				}
				seen := map[string]bool{}
				var name string
				var got []string
				_, err = pgx.ForEachRow(rows, []any{&name, &got}, func() error {
					seen[name] = true
					e, ok := l.objects[section][name]
					if !ok {
						t.Errorf("%s is not listed in db/privileges.md", name)
						return nil
					}
					slices.Sort(got)
					if want := e.rights[role]; !slices.Equal(got, want) {
						t.Errorf("%s: %s has %v, the list says %v", name, role, got, want)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				for name := range l.objects[section] {
					if !seen[name] {
						t.Errorf("%s is listed in db/privileges.md but does not exist", name)
					}
				}
			})
		}
	}
}

// TestRolesHaveNoOtherPower covers what the list does not show: logins that
// are not listed, role attributes, memberships, rights on the database and
// its schemas, rights that a role may pass on, and functions with their
// owner's rights that trust the caller's search_path.
func TestRolesHaveNoOtherPower(t *testing.T) {
	l := readList(t)
	pools := connections(t)
	known := append(sortedKeys(l.service), "arb", "arb_migrate")
	if got := texts(t, admin(t), `SELECT rolname FROM pg_roles WHERE rolcanlogin AND rolname <> ALL ($1)`, known); len(got) > 0 {
		t.Errorf("login roles %v are not listed in db/privileges.md", got)
	}
	if got := texts(t, admin(t), `
		SELECT oid::regprocedure::text FROM pg_proc
		WHERE prosecdef AND NOT coalesce(proconfig @> ARRAY['search_path=pg_catalog, pg_temp'], false)`); len(got) > 0 {
		t.Errorf("SECURITY DEFINER without a fixed search_path: %v", got)
	}
	for role, pool := range pools {
		t.Run(role, func(t *testing.T) {
			if got := texts(t, pool, `
				SELECT 'attribute' FROM pg_roles WHERE rolname = current_user
					AND (rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls)
				UNION ALL
				SELECT 'member of ' || roleid::regrole FROM pg_auth_members WHERE member = current_user::regrole
				UNION ALL
				SELECT p.priv || ' on the database' FROM unnest(ARRAY['CREATE', 'TEMPORARY']) AS p(priv)
					WHERE has_database_privilege(current_database(), p.priv)
				UNION ALL
				SELECT 'CREATE in schema ' || nspname FROM pg_namespace WHERE has_schema_privilege(oid, 'CREATE')
				UNION ALL
				SELECT 'grant option on ' || o.name FROM (
					SELECT oid::regclass::text, relacl FROM pg_class
					UNION ALL
					SELECT attrelid::regclass || '.' || attname, attacl FROM pg_attribute
					UNION ALL
					SELECT oid::regprocedure::text, proacl FROM pg_proc
				) o (name, acl), aclexplode(o.acl) a
				WHERE a.is_grantable AND a.grantee = current_user::regrole`); len(got) > 0 {
				t.Errorf("unexpected rights: %v", got)
			}
		})
	}
}

// generatedQueries are the queries sqlc generated for each program, by the
// role it logs in with.
var generatedQueries = map[string][]string{
	"arb_app":      {"internal/history/historydb", "internal/partition/partitiondb"},
	"arb_api":      {"internal/access/accessdb", "internal/api/apidb", "internal/notify/notifyapidb"},
	"arb_notifier": {"internal/notify/notifydb"},
	"arb_operator": {"internal/partition/partitiondb"},
}

// operatorQueries are the queries of internal/partition that partitionctl
// runs. The engine is refused those that move a partition or write the audit.
var (
	operatorQueries = []string{"ListAssignments", "InstanceHeartbeatAgeMS", "HandOver", "Bump", "RecordHandover"}
	operatorOnly    = []string{"HandOver", "RecordHandover"}
)

// TestRolesCanRunTheirQueries plans every generated query as the role of its
// program, so that a missing right shows even when a query is rarely run.
// EXPLAIN checks the rights on tables, columns and functions without
// executing the query, but neither those on the sequence of a serial column
// nor those a function needs inside.
func TestRolesCanRunTheirQueries(t *testing.T) {
	pools := connections(t)
	covered := map[string]bool{}
	for role, dirs := range generatedQueries {
		for _, dir := range dirs {
			covered[dir] = true
			for name, query := range constants(t, dir) {
				if role == "arb_operator" && !slices.Contains(operatorQueries, name) {
					continue
				}
				t.Run(role+"/"+name, func(t *testing.T) {
					// The simple protocol leaves the placeholders to GENERIC_PLAN.
					_, err := pools[role].Exec(t.Context(), "EXPLAIN (GENERIC_PLAN) "+query, pgx.QueryExecModeSimpleProtocol)
					if role == "arb_app" && slices.Contains(operatorOnly, name) {
						wantRefused(t, err)
					} else if err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
	files, err := filepath.Glob("../internal/*/*db/*.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if dir := strings.TrimPrefix(filepath.Dir(file), "../"); !covered[dir] {
			t.Errorf("no role is given for the queries in %s", dir)
		}
	}
}

// constants returns the SQL constants of a generated package by query name.
func constants(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob("../" + dir + "/*.sql.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no generated queries in %s: %v", dir, err)
	}
	out := map[string]string{}
	for _, file := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Values) != 1 {
				return true
			}
			literal, ok := spec.Values[0].(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			query, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatal(err)
			}
			if rest, ok := strings.CutPrefix(query, "-- name: "); ok {
				name, _, _ := strings.Cut(rest, " ")
				// The name line is a comment and must stay on its own line.
				out[name] = "\n" + query
			}
			return true
		})
	}
	if len(out) == 0 {
		t.Fatalf("no queries found in %s", dir)
	}
	return out
}

const auditInsert = `INSERT INTO arb.access_audit (action, target) VALUES ('grant.add', 'x')`

// TestRefusals runs the statements an intruder would try as each role.
func TestRefusals(t *testing.T) {
	pools := connections(t)
	user := testUser(t, pools["arb_api"])
	refused := map[string][]string{
		"arb_app": {
			auditInsert,
			`UPDATE arb.partition_assignments SET owner = 'x'`,
			`DELETE FROM arb.partition_assignments`,
			`INSERT INTO arb.partition_handovers (partition, action, from_owner, to_owner, epoch) VALUES ('p', 'handover', 'a', 'b', 1)`,
			`SELECT arb.record_notifier_audit('telegram.sender.halted', 'telegram', '{}')`,
		},
		"arb_api": {
			`UPDATE arb.access_audit SET action = 'x'`,
			`DELETE FROM arb.access_audit`,
			`UPDATE arb.notify_deliveries SET state = 'sent'`,
			`SELECT arb.record_notifier_audit('telegram.sender.halted', 'telegram', '{}')`,
		},
		"arb_notifier": {
			auditInsert,
			`SELECT password_hash FROM arb.users`,
			`SELECT * FROM arb.sessions`,
			`UPDATE arb.telegram_settings SET channel_chat_id = 1`,
			// Actions outside the list, and listed ones with another target.
			`SELECT arb.record_notifier_audit('grant.add', '` + user + `', '{}')`,
			`SELECT arb.record_notifier_audit(NULL, 'telegram', '{}')`,
			`SELECT arb.record_notifier_audit('telegram.sender.halted', '` + user + `', '{}')`,
			`SELECT arb.record_notifier_audit('telegram.bind', 'telegram', '{}')`,
			`SELECT arb.record_notifier_audit('telegram.bind', gen_random_uuid()::text, '{}')`,
			`SELECT arb.record_notifier_audit('telegram.bind', NULL, '{}')`,
			`SELECT arb.record_notifier_audit('channel.member.untracked_removed', '` + user + `', '{}')`,
			`SELECT arb.record_notifier_audit('telegram.sender.halted', 'telegram', jsonb_build_object('reason', repeat('x', 2048)))`,
		},
		"arb_operator": {
			auditInsert,
			`SELECT * FROM arb.users`,
			`DELETE FROM arb.partition_assignments`,
			`INSERT INTO arb.partition_handovers (partition, action, from_owner, to_owner, epoch, recorded_by) VALUES ('p', 'bump', 'a', 'a', 1, 'arb_app')`,
			`UPDATE arb.partition_handovers SET forced = false`,
			`DELETE FROM arb.partition_handovers`,
		},
	}
	for _, table := range []string{"users", "invitations", "grants", "sessions", "api_keys", "user_settings", "access_audit"} {
		refused["arb_app"] = append(refused["arb_app"],
			`SELECT * FROM arb.`+table, `INSERT INTO arb.`+table+` DEFAULT VALUES`, `DELETE FROM arb.`+table)
	}
	for role, statements := range refused {
		for _, statement := range statements {
			t.Run(role+"/"+statement, func(t *testing.T) {
				wantRefused(t, inRollback(t, pools[role], func(tx pgx.Tx) error {
					_, err := tx.Exec(t.Context(), statement)
					return err
				}))
			})
		}
	}
}

// TestNotifierAudit checks the rows the audit function writes: the actor
// follows from the action.
func TestNotifierAudit(t *testing.T) {
	pools := connections(t)
	user := testUser(t, pools["arb_api"])
	for _, tc := range []struct {
		action, target string
		actor          *string
	}{
		{"telegram.sender.halted", "telegram", nil},
		{"telegram.sender.resumed", "telegram", nil},
		{"channel.member.untracked_removed", "7000000001", nil},
		{"telegram.bind", user, &user},
		{"telegram.bind_refused", user, &user},
		{"channel.member.add", user, &user},
		{"channel.member.remove", user, &user},
	} {
		t.Run(tc.action, func(t *testing.T) {
			// The detail finds the row again; the notifier cannot read the audit.
			mark := fmt.Sprintf(`{"test": %q}`, rowMark(t, pools["arb_api"]))
			if _, err := pools["arb_notifier"].Exec(t.Context(),
				`SELECT arb.record_notifier_audit($1, $2, $3)`, tc.action, tc.target, mark); err != nil {
				t.Fatal(err)
			}
			var action, target string
			var actor *string
			if err := pools["arb_api"].QueryRow(t.Context(),
				`SELECT action, target, actor_user_id::text FROM arb.access_audit WHERE detail = $1`, mark).Scan(&action, &target, &actor); err != nil {
				t.Fatal(err)
			}
			if action != tc.action || target != tc.target || (actor == nil) != (tc.actor == nil) || (actor != nil && *actor != *tc.actor) {
				t.Errorf("stored action %s, target %s, actor %v", action, target, actor)
			}
		})
	}
}

// TestNotifierAuditFitsTheLongestReason records a halt whose reason has the
// most bytes a Telegram error keeps (telegram.Error.Reason), all of them
// characters that JSON escapes to six bytes.
func TestNotifierAuditFitsTheLongestReason(t *testing.T) {
	detail, err := json.Marshal(map[string]string{"from": "disabled", "reason": strings.Repeat("\x01", 200)})
	if err != nil {
		t.Fatal(err)
	}
	err = inRollback(t, connections(t)["arb_notifier"], func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SELECT arb.record_notifier_audit('telegram.sender.halted', 'telegram', $1)`, detail)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNewObjectsAreClosed creates a table and a function the way a migration
// does, without any grant.
func TestNewObjectsAreClosed(t *testing.T) {
	roles := sortedKeys(connections(t))
	_ = inRollback(t, admin(t), func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL ROLE arb_migrate;
			CREATE TABLE arb.new_table (id serial, marker text);
			CREATE FUNCTION arb.new_function() RETURNS integer LANGUAGE sql AS 'SELECT 1';
			INSERT INTO arb.new_table (marker) VALUES ('the owner may')`); err != nil {
			t.Fatal(err)
		}
		for _, role := range roles {
			for _, statement := range []string{
				`SELECT * FROM arb.new_table`, `INSERT INTO arb.new_table (marker) VALUES ('x')`,
				`UPDATE arb.new_table SET marker = 'x'`, `DELETE FROM arb.new_table`,
				`SELECT nextval('arb.new_table_id_seq')`, `SELECT arb.new_function()`,
			} {
				// A nested transaction is a savepoint: it also undoes SET ROLE.
				err := pgx.BeginFunc(t.Context(), tx, func(tx pgx.Tx) error {
					if _, err := tx.Exec(t.Context(), `SET LOCAL ROLE `+role); err != nil {
						return err
					}
					_, err := tx.Exec(t.Context(), statement)
					return err
				})
				t.Run(role+"/"+statement, func(t *testing.T) { wantRefused(t, err) })
			}
		}
		return nil
	})
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func texts(t *testing.T, pool *pgxpool.Pool, query string, args ...any) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func rowMark(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	return texts(t, pool, `SELECT gen_random_uuid()::text`)[0]
}

// testUser creates an account that cannot log in. It stays, as every account
// does: nobody may delete one.
func testUser(t *testing.T, api *pgxpool.Pool) string {
	t.Helper()
	return texts(t, api, `INSERT INTO arb.users (username, password_hash, role, disabled_at)
		VALUES ('roles-' || left(gen_random_uuid()::text, 8), 'x', 'member', now()) RETURNING user_id::text`)[0]
}

// inRollback runs fn in a transaction that is always rolled back.
func inRollback(t *testing.T, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	return fn(tx)
}

// wantRefused accepts only a refused right (SQLSTATE 42501), so that a
// misspelled table or column does not pass as one.
func wantRefused(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("got %v, want SQLSTATE 42501", err)
	}
}
