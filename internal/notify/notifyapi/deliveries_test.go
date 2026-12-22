package notifyapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

func TestDeliveryLists(t *testing.T) {
	f := newFixture(t)
	a, b, admin := f.member(t, access.GrantBot), f.member(t, access.GrantBot), f.admin(t)
	ruleA, ruleB := f.createRule(t, a), f.createRule(t, b)
	shared := call[ruleJSON](t, f, admin, "POST", "/v1/admin/rules", newRule(), 201)
	f.deliver(t, ruleA.RuleID, a.id, 3)
	f.deliver(t, ruleB.RuleID, b.id, 2)
	f.deliver(t, shared.RuleID, pgtype.UUID{}, 2)

	type page = deliveriesJSON[deliveryJSON]
	first := call[page](t, f, a, "GET", "/v1/deliveries?limit=2", nil, 200)
	if len(first.Deliveries) != 2 || first.Next == nil || first.Deliveries[0].DeliveryID < first.Deliveries[1].DeliveryID {
		t.Fatalf("first page %+v", first)
	}
	d := first.Deliveries[0]
	if d.State != "unknown" || *d.LastError != "sanitized reason" || !strings.Contains(string(d.Payload), "synthetic:BTC") || d.SentAt != nil {
		t.Fatalf("delivery %+v", d)
	}
	// A delivery inserted between the pages appears on neither.
	f.deliver(t, ruleA.RuleID, a.id, 1)
	second := call[page](t, f, a, "GET", "/v1/deliveries?limit=2&after="+*first.Next, nil, 200)
	if len(second.Deliveries) != 1 || second.Next != nil || second.Deliveries[0].DeliveryID >= first.Deliveries[1].DeliveryID {
		t.Fatalf("second page %+v", second)
	}
	for _, c := range []struct {
		caller
		rule string
		n    int
	}{{a, ruleA.RuleID, 4}, {b, ruleB.RuleID, 2}} {
		all := call[page](t, f, c.caller, "GET", "/v1/deliveries", nil, 200)
		if len(all.Deliveries) != c.n {
			t.Fatalf("%d deliveries, want %d", len(all.Deliveries), c.n)
		}
		for _, d := range all.Deliveries {
			if d.RuleID != c.rule || d.Target != "bot" {
				t.Fatalf("a member sees %+v", d)
			}
		}
	}
	// The admin's own list is empty; the admin list holds everything.
	if own := f.do(t, admin, "GET", "/v1/deliveries", nil); strings.TrimSpace(own.Body.String()) != `{"deliveries":[],"next":null}` {
		t.Fatalf("the admin's own deliveries: %s", own.Body)
	}
	all := call[deliveriesJSON[adminDeliveryJSON]](t, f, admin, "GET", "/v1/admin/deliveries", nil, 200)
	users := map[string]int{}
	for _, d := range all.Deliveries {
		if d.Username == nil {
			users[d.Target]++
		} else {
			users[*d.Username]++
		}
	}
	if len(all.Deliveries) != 8 || users[a.name] != 4 || users[b.name] != 2 || users["channel"] != 2 {
		t.Fatalf("admin deliveries by user: %v", users)
	}
	call[any](t, f, a, "GET", "/v1/deliveries?after=x", nil, 400)
	call[any](t, f, admin, "GET", "/v1/admin/deliveries?limit=101", nil, 400)
}

// TestDeliveryListsUseTheirOwnPool closes that pool: only the two lists
// fail, so they cannot hold a connection the credential checks need.
func TestDeliveryListsUseTheirOwnPool(t *testing.T) {
	f := newFixtureWith(t, func(c *Config) { c.DeliveryReads.Close() })
	m, admin := f.member(t, access.GrantBot), f.admin(t)
	call[any](t, f, m, "GET", "/v1/deliveries", nil, 503)
	call[any](t, f, admin, "GET", "/v1/admin/deliveries", nil, 503)
	call[any](t, f, m, "GET", "/v1/rules", nil, 200)
	call[any](t, f, admin, "GET", membersPath, nil, 200)
}

// captured records a statement instead of running it.
type captured struct {
	notifyapidb.DBTX
	sql  string
	args []any
}

var errCaptured = errors.New("captured")

func (c *captured) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.sql, c.args = sql, args
	return nil, errCaptured
}

// TestOwnDeliveriesPlan measures the per-user list on a log of 200,000
// deliveries by five other users: without a user_id index a page must still
// read the caller's own deliveries, not the log, whether the caller has
// none, a few or thousands. Few users are the hard case: each looks like a
// large share of the log, which makes scanning all of it look cheap.
func TestOwnDeliveriesPlan(t *testing.T) {
	adminDSN := os.Getenv("ARB_TEST_POSTGRES_ADMIN_DSN")
	if adminDSN == "" {
		t.Skip("ARB_TEST_POSTGRES_ADMIN_DSN not set (needed to ANALYZE)")
	}
	f := newFixture(t)
	admin, err := pgx.Connect(t.Context(), adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	const others = 200_000
	// Bulk rows go in as the superuser: arb_notifier's statements are
	// limited to 5 s.
	if _, err := admin.Exec(t.Context(), `
		WITH u AS (INSERT INTO arb.users (username, password_hash, role)
			SELECT 'plan-' || left(gen_random_uuid()::text, 8) || i, 'x', 'member' FROM generate_series(1, 5) AS i RETURNING user_id),
		r AS (INSERT INTO arb.notify_rules (owner_user_id, target, preset_version, requested_quote, metric, threshold)
			SELECT user_id, 'bot', 'demo-preset-1', '100', 'return_pct', 1 FROM u, generate_series(1, 4) RETURNING rule_id)
		SELECT count(*) FROM r`); err != nil {
		t.Fatal(err)
	}
	bulk := func(owners string, perRule int) {
		t.Helper()
		if _, err := admin.Exec(t.Context(), `INSERT INTO arb.notify_deliveries (rule_id, rule_version, route_key, episode_id,
				arming_revision, payload_revision, target, user_id, payload, calculated_at_ms, expires_at_ms, min_remaining_ms, state)
			SELECT r.rule_id, 1, 'synthetic:BTC|binance|bybit', i || '.synthetic_BTC.demo-preset-1.100-a', 1, 1, 'bot', r.owner_user_id,
				jsonb_build_object('asset_id', 'synthetic:BTC', 'pad', repeat('x', 350)), 0, 0, 0, 'expired'
			FROM generate_series(1, $1::int) AS i, arb.notify_rules r WHERE `+owners+` ORDER BY i`, perRule); err != nil {
			t.Fatal(err)
		}
	}
	none, few, many := f.member(t, access.GrantBot), f.member(t, access.GrantBot), f.member(t, access.GrantBot)
	for _, c := range []caller{none, few, many} {
		for range 20 {
			f.createRule(t, c)
		}
	}
	// The callers' deliveries are the oldest: walking the log backwards
	// from its end looks cheap for a user with many, and reads everyone
	// else's rows first.
	bulk("r.owner_user_id = '"+few.id.String()+"'", 1)
	bulk("r.owner_user_id = '"+many.id.String()+"'", 250)
	bulk("r.owner_user_id IN (SELECT user_id FROM arb.users WHERE username LIKE 'plan-%')", others/20)
	if _, err := admin.Exec(t.Context(), `ANALYZE arb.notify_deliveries, arb.notify_rules`); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name string
		caller
		own int64
	}{{"none", none, 0}, {"few", few, 20}, {"many", many, 5000}} {
		stmt := &captured{}
		if _, err := notifyapidb.New(stmt).ListOwnDeliveries(t.Context(), notifyapidb.ListOwnDeliveriesParams{UserID: c.id, RowLimit: 51}); !errors.Is(err, errCaptured) {
			t.Fatal(err)
		}
		// Both plans the prepared statement can get.
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			var raw []byte
			err := pgx.BeginFunc(t.Context(), f.app, func(tx pgx.Tx) error {
				if _, err := tx.Exec(t.Context(), "SET LOCAL plan_cache_mode = "+mode); err != nil {
					return err
				}
				return tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+stmt.sql, stmt.args...).Scan(&raw)
			})
			if err != nil {
				t.Fatal(err)
			}
			scanned, how, ms := deliveriesScan(t, raw)
			t.Logf("%s (%d own deliveries), %s: scanned %d of the log by %s in %.1f ms", c.name, c.own, mode, scanned, how, ms)
			if scanned > c.own {
				t.Errorf("%s, %s: scanned %d deliveries for a user who has %d: %s", c.name, mode, scanned, c.own, raw)
			}
		}
	}
}

// deliveriesScan returns how many deliveries a plan read, how, and its
// execution time.
func deliveriesScan(t *testing.T, raw []byte) (scanned int64, how string, ms float64) {
	t.Helper()
	var doc []struct {
		Plan map[string]any `json:"Plan"`
		Time float64        `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		t.Fatalf("plan %s: %v", raw, err)
	}
	num := func(n map[string]any, k string) float64 { v, _ := n[k].(float64); return v }
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		if n["Relation Name"] == "notify_deliveries" {
			scanned += int64((num(n, "Actual Rows") + num(n, "Rows Removed by Filter") + num(n, "Rows Removed by Index Recheck")) * num(n, "Actual Loops"))
			how, _ = n["Node Type"].(string)
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			walk(c.(map[string]any))
		}
	}
	walk(doc[0].Plan)
	return scanned, how, doc[0].Time
}
