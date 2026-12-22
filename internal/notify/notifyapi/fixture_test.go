package notifyapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/api"
	"github.com/mioxin/arb-info/internal/topology"
)

const testBot = "arb_test_bot"

func demoTopology(t testing.TB) topology.Config {
	t.Helper()
	topo, err := topology.Load("../../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	return topo
}

// fixture serves the notify routes behind the real access checks on a
// disposable, migrated database. ARB_TEST_POSTGRES_DSN logs in as arb_app,
// the role the API runs as, so a missing or excessive grant shows;
// ARB_TEST_NOTIFIER_DSN logs in as arb_notifier and plays the notifier.
// The tests clear the notify tables, so they run one at a time.
type fixture struct {
	app, notifier *pgxpool.Pool
	access        *access.Service
	api           *API
	handler       http.Handler
	logs          *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, func(*Config) {})
}

// newFixtureWith adjusts the configuration; the limits are out of the way
// unless a test sets them.
func newFixtureWith(t *testing.T, adjust func(*Config)) *fixture {
	t.Helper()
	appDSN, notifierDSN := os.Getenv("ARB_TEST_POSTGRES_DSN"), os.Getenv("ARB_TEST_NOTIFIER_DSN")
	if appDSN == "" || notifierDSN == "" {
		t.Skip("ARB_TEST_POSTGRES_DSN and ARB_TEST_NOTIFIER_DSN not set")
	}
	connect := func(dsn, role string) *pgxpool.Pool {
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		var user string
		if err := pool.QueryRow(context.Background(), `SELECT current_user`).Scan(&user); err != nil || user != role {
			t.Fatalf("connected as %q (%v), want %s", user, err, role)
		}
		return pool
	}
	f := &fixture{app: connect(appDSN, "arb_app"), notifier: connect(notifierDSN, "arb_notifier"), logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewTextHandler(f.logs, nil))
	reads, err := pgxpool.NewWithConfig(context.Background(), api.LogPoolConfig(f.app.Config()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reads.Close)
	cfg := Config{
		Pool: f.app, DeliveryReads: reads, Topology: demoTopology(t), BotUsername: testBot, Logger: logger,
		BindingLimit: access.NewLimiter(time.Microsecond, 1000), ChangeLimit: access.NewLimiter(time.Microsecond, 1000),
	}
	adjust(&cfg)
	if f.api, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	f.access = access.NewService(f.app, access.Config{
		Argon2: access.Argon2Params{Memory: 8, Time: 1, Threads: 1}, HashSlots: 8, HashWait: 5 * time.Second,
	})
	f.handler = access.Handler(access.HTTPConfig{Service: f.access, InsecureCookies: true, Logger: logger}, f.api.Routes()...)
	f.clear(t)
	t.Cleanup(func() { f.clear(t) })
	return f
}

// clear leaves the notify tables as the migration created them.
func (f *fixture) clear(t *testing.T) {
	t.Helper()
	f.asNotifier(t, `DELETE FROM arb.notify_deliveries`)
	f.asNotifier(t, `DELETE FROM arb.channel_memberships`)
	f.asNotifier(t, `UPDATE arb.telegram_bindings SET state = 'revoked' WHERE state <> 'revoked'`)
	f.asNotifier(t, `UPDATE arb.telegram_settings SET channel_title = NULL, rights = NULL, rights_ok = false,
		rights_error = NULL, rights_checked_at = NULL, sender_state = 'disabled', sender_error = NULL, sender_checked_at = NULL`)
	f.asApp(t, `DELETE FROM arb.notify_rules`)
	f.asApp(t, `DELETE FROM arb.telegram_binding_tokens`)
	f.asApp(t, `UPDATE arb.telegram_settings SET channel_chat_id = NULL, updated_by = NULL`)
}

func (f *fixture) asApp(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.app.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) asNotifier(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.notifier.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.app.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// caller is a set of credentials.
type caller struct {
	id           pgtype.UUID
	name         string
	session, key string
}

// withKey calls with a key instead of the session.
func (c caller) withKey(key string) caller { return caller{id: c.id, name: c.name, key: key} }

func (f *fixture) user(t *testing.T, role string, grants ...string) caller {
	t.Helper()
	ctx := context.Background()
	const password = "a long enough password"
	inv, err := f.access.CreateInvitation(ctx, pgtype.UUID{}, role, grants, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c := caller{name: "n-" + strings.ToLower(rand.Text()[:12])}
	if c.id, err = f.access.Register(ctx, inv.Token, c.name, password); err != nil {
		t.Fatal(err)
	}
	sess, err := f.access.Login(ctx, c.name, password)
	if err != nil {
		t.Fatal(err)
	}
	c.session = sess.Token
	return c
}

func (f *fixture) member(t *testing.T, grants ...string) caller {
	t.Helper()
	return f.user(t, access.RoleMember, grants...)
}

func (f *fixture) admin(t *testing.T) caller {
	t.Helper()
	return f.user(t, access.RoleAdmin)
}

// key issues a key of c, who needs the api grant.
func (f *fixture) key(t *testing.T, c caller, scopes ...string) caller {
	t.Helper()
	p := access.Principal{UserID: c.id, Kind: access.KindSession, Grants: []string{access.GrantAPI}}
	k, err := f.access.CreateKey(context.Background(), p, "test", scopes)
	if err != nil {
		t.Fatal(err)
	}
	return c.withKey(k.Secret)
}

func (f *fixture) revoke(t *testing.T, c caller, grant string) {
	t.Helper()
	if err := f.access.SetGrant(context.Background(), pgtype.UUID{}, c.id, grant, false); err != nil {
		t.Fatal(err)
	}
}

var accountSeq atomic.Int64

func newAccount() int64 { return time.Now().UnixMicro() + accountSeq.Add(1) }

// bind binds a fresh Telegram account to c, as the notifier does.
func (f *fixture) bind(t *testing.T, c caller) int64 {
	t.Helper()
	account := newAccount()
	f.asNotifier(t, `INSERT INTO arb.telegram_bindings (user_id, telegram_user_id, telegram_username, chat_id, state)
		VALUES ($1, $2, 'tg_name', $2, 'active')
		ON CONFLICT (user_id) DO UPDATE SET telegram_user_id = EXCLUDED.telegram_user_id, chat_id = EXCLUDED.chat_id, state = 'active'`, c.id, account)
	return account
}

// deliver inserts count deliveries of a rule; owner is invalid for a
// channel delivery.
func (f *fixture) deliver(t *testing.T, ruleID string, owner pgtype.UUID, count int) {
	t.Helper()
	f.asNotifier(t, `INSERT INTO arb.notify_deliveries (rule_id, rule_version, route_key, episode_id, arming_revision,
			payload_revision, target, user_id, payload, calculated_at_ms, expires_at_ms, min_remaining_ms, state, last_error)
		SELECT $1, 1, 'r', gen_random_uuid()::text, 1, 1, CASE WHEN $2::uuid IS NULL THEN 'channel' ELSE 'bot' END, $2,
			'{"asset_id": "synthetic:BTC", "net_profit_quote": "1.5"}', 1, 2, 0, 'unknown', 'sanitized reason'
		FROM generate_series(1, $3::int)`, ruleID, owner, count)
}

// do sends one request; body may be a string of raw JSON.
func (f *fixture) do(t testing.TB, c caller, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader = http.NoBody
	switch b := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Error(err)
		}
		reader = bytes.NewReader(raw)
	}
	r := httptest.NewRequest(method, path, reader)
	if c.session != "" {
		r.AddCookie(&http.Cookie{Name: access.InsecureCookie, Value: c.session})
	}
	if c.key != "" {
		r.Header.Set("Authorization", "Bearer "+c.key)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// call sends a request that must answer want and decodes its body.
func call[T any](t *testing.T, f *fixture, c caller, method, path string, body any, want int) T {
	t.Helper()
	w := f.do(t, c, method, path, body)
	if w.Code != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	var out T
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, w.Body)
		}
	}
	return out
}

type object = map[string]any

// newRule is a valid rule body.
func newRule() object {
	return object{"preset_version": "demo-preset-1", "requested_quote": "100", "metric": "net_profit_quote", "threshold": "1.5"}
}

func (f *fixture) createRule(t *testing.T, c caller) ruleJSON {
	t.Helper()
	return call[ruleJSON](t, f, c, "POST", "/v1/rules", newRule(), http.StatusCreated)
}

// audits returns the details of an action on a target, oldest first.
func (f *fixture) audits(t *testing.T, action, target string) []object {
	t.Helper()
	rows, err := f.app.Query(context.Background(),
		`SELECT actor_user_id IS NOT NULL, detail FROM arb.access_audit WHERE action = $1 AND target = $2 ORDER BY audit_id`, action, target)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []object
	for rows.Next() {
		var actor bool
		var detail object
		if err := rows.Scan(&actor, &detail); err != nil {
			t.Fatal(err)
		}
		if !actor {
			t.Errorf("%s on %s has no actor", action, target)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantAudits checks how often each action was audited on target.
func (f *fixture) wantAudits(t *testing.T, target string, want map[string]int) {
	t.Helper()
	for action, n := range want {
		if got := len(f.audits(t, action, target)); got != n {
			t.Errorf("%d audit rows of %s on %s, want %d", got, action, target, n)
		}
	}
}
