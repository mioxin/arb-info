package notifyapi

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/access"
)

func TestRuleLifecycle(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	body := newRule()
	body["threshold"], body["rearm_below"], body["venues"] = "2.50", "2", []string{"bybit", "binance"}
	rule := call[ruleJSON](t, f, m, "POST", "/v1/rules", body, 201)
	if rule.RuleVersion != 1 || rule.Threshold != "2.5" || rule.RearmBelow == nil || *rule.RearmBelow != "2" ||
		rule.MinIntervalS != 600 || !rule.Enabled || !rule.Valid || rule.Reason != nil ||
		rule.Assets == nil || !slices.Equal(rule.Venues, []string{"binance", "bybit"}) {
		t.Fatalf("created %+v", rule)
	}
	at := "/v1/rules/" + rule.RuleID

	// An edit replaces the rule: omitted optional fields take the defaults.
	edit := newRule()
	edit["enabled"] = false
	edited := call[ruleJSON](t, f, m, "PUT", at, edit, 200)
	if edited.RuleVersion != 2 || edited.Threshold != "1.5" || edited.RearmBelow != nil || edited.Enabled || len(edited.Venues) != 0 {
		t.Fatalf("edited %+v", edited)
	}
	for _, bad := range []any{
		"", "null", "[]", "{", `{"unknown": 1}`, `{"threshold": 1.5}`, `{"threshold": NaN}`,
		`{"preset_version": "` + strings.Repeat("x", maxBody) + `"}`, object{"threshold": "1"},
	} {
		if w := f.do(t, m, "PUT", at, bad); w.Code != http.StatusBadRequest {
			t.Errorf("body %.40v: %d", bad, w.Code)
		}
	}
	list := call[rulesJSON](t, f, m, "GET", "/v1/rules", nil, 200)
	if len(list.Rules) != 1 || list.Rules[0].RuleVersion != 2 || list.Next != nil {
		t.Fatalf("a refused edit changed the rule: %+v", list)
	}

	// The rule leaves the list; its deliveries stay readable.
	f.deliver(t, rule.RuleID, m.id, 1)
	call[any](t, f, m, "DELETE", at, nil, 204)
	call[any](t, f, m, "DELETE", at, nil, 404)
	call[any](t, f, m, "PUT", at, edit, 404)
	if list := call[rulesJSON](t, f, m, "GET", "/v1/rules", nil, 200); list.Rules == nil || len(list.Rules) != 0 {
		t.Fatalf("a deleted rule is listed: %+v", list)
	}
	log := call[deliveriesJSON[deliveryJSON]](t, f, m, "GET", "/v1/deliveries", nil, 200)
	if len(log.Deliveries) != 1 || log.Deliveries[0].RuleID != rule.RuleID {
		t.Fatalf("deliveries of the deleted rule: %+v", log)
	}
	f.wantAudits(t, rule.RuleID, map[string]int{"rule.create": 1, "rule.update": 1, "rule.delete": 1, "rule.shared.update": 0})
	if d := f.audits(t, "rule.update", rule.RuleID)[0]; d["rule_version"] != 2.0 || d["threshold"] != "1.5" {
		t.Fatalf("audit detail %v", d)
	}
}

// TestRuleOwnership checks that no path reaches a rule outside its scope.
func TestRuleOwnership(t *testing.T) {
	f := newFixture(t)
	a, b, admin := f.member(t, access.GrantBot), f.member(t, access.GrantBot), f.user(t, access.RoleAdmin, access.GrantBot)
	own := f.createRule(t, a)
	shared := call[ruleJSON](t, f, admin, "POST", "/v1/admin/rules", newRule(), 201)
	for name, tt := range map[string]struct {
		caller
		path string
	}{
		"another member's rule":            {b, "/v1/rules/" + own.RuleID},
		"a member's rule as the admin":     {admin, "/v1/rules/" + own.RuleID},
		"a shared rule as a member":        {b, "/v1/rules/" + shared.RuleID},
		"a shared rule as the admin's own": {admin, "/v1/rules/" + shared.RuleID},
		"a personal rule as shared":        {admin, "/v1/admin/rules/" + own.RuleID},
		"a malformed ID":                   {a, "/v1/rules/x"},
	} {
		if w := f.do(t, tt.caller, "PUT", tt.path, newRule()); w.Code != http.StatusNotFound {
			t.Errorf("edit %s: %d", name, w.Code)
		}
		if w := f.do(t, tt.caller, "DELETE", tt.path, nil); w.Code != http.StatusNotFound {
			t.Errorf("delete %s: %d", name, w.Code)
		}
	}
	for _, c := range []caller{b, admin} {
		if list := call[rulesJSON](t, f, c, "GET", "/v1/rules", nil, 200); len(list.Rules) != 0 {
			t.Errorf("%s sees %+v", c.name, list.Rules)
		}
	}
	list := call[rulesJSON](t, f, admin, "GET", "/v1/admin/rules", nil, 200)
	if len(list.Rules) != 1 || list.Rules[0].RuleID != shared.RuleID || list.Rules[0].RuleVersion != 1 {
		t.Errorf("shared rules %+v", list)
	}
	if mine := call[rulesJSON](t, f, a, "GET", "/v1/rules", nil, 200); len(mine.Rules) != 1 || mine.Rules[0].RuleVersion != 1 {
		t.Errorf("the owner's rules %+v", mine)
	}
	f.wantAudits(t, shared.RuleID, map[string]int{"rule.shared.create": 1, "rule.create": 0})
}

// TestRulesWithoutBotGrant: a user who lost the grant can list and delete
// their rules, and neither create nor edit one.
func TestRulesWithoutBotGrant(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	at := "/v1/rules/" + f.createRule(t, m).RuleID
	f.revoke(t, m, access.GrantBot)
	call[any](t, f, m, "POST", "/v1/rules", newRule(), 403)
	call[any](t, f, m, "PUT", at, newRule(), 403)
	if list := call[rulesJSON](t, f, m, "GET", "/v1/rules", nil, 200); len(list.Rules) != 1 {
		t.Fatalf("rules %+v", list)
	}
	call[any](t, f, m, "DELETE", at, nil, 204)
}

func TestRetiredPreset(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	rule := f.createRule(t, m)
	f.asApp(t, `UPDATE arb.notify_rules SET preset_version = 'gone' WHERE rule_id = $1`, rule.RuleID)
	got := call[rulesJSON](t, f, m, "GET", "/v1/rules", nil, 200).Rules[0]
	if got.Valid || got.Reason == nil || *got.Reason != "preset retired" {
		t.Fatalf("retired rule %+v", got)
	}
	if got := call[ruleJSON](t, f, m, "PUT", "/v1/rules/"+rule.RuleID, newRule(), 200); !got.Valid || got.RuleVersion != 2 {
		t.Fatalf("a current preset did not repair the rule: %+v", got)
	}
}

// parallel runs n calls at once and counts their statuses.
func parallel(n int, do func() int) map[int]int {
	codes := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { <-start; codes[i] = do() })
	}
	close(start)
	wg.Wait()
	count := map[int]int{}
	for _, c := range codes {
		count[c]++
	}
	return count
}

func TestRuleCapUnderConcurrentCreates(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	for range maxRules - 3 {
		f.createRule(t, m)
	}
	got := parallel(10, func() int { return f.do(t, m, "POST", "/v1/rules", newRule()).Code })
	if got[201] != 3 || got[409] != 7 {
		t.Fatalf("statuses %v, want 3x201 and 7x409", got)
	}
	list := call[rulesJSON](t, f, m, "GET", "/v1/rules", nil, 200)
	if len(list.Rules) != maxRules {
		t.Fatalf("%d rules", len(list.Rules))
	}
	// A deleted rule makes room, and the cap is per user.
	call[any](t, f, m, "DELETE", "/v1/rules/"+list.Rules[0].RuleID, nil, 204)
	f.createRule(t, m)
	call[any](t, f, m, "POST", "/v1/rules", newRule(), 409)
	f.createRule(t, f.member(t, access.GrantBot))
}

func TestConcurrentEditsCountVersions(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	rule := f.createRule(t, m)
	const n = 10
	if got := parallel(n, func() int { return f.do(t, m, "PUT", "/v1/rules/"+rule.RuleID, newRule()).Code }); got[200] != n {
		t.Fatalf("statuses %v", got)
	}
	if v := call[rulesJSON](t, f, m, "GET", "/v1/rules", nil, 200).Rules[0].RuleVersion; v != n+1 {
		t.Fatalf("version %d after %d edits", v, n)
	}
}

func TestSharedRulePaging(t *testing.T) {
	f := newFixture(t)
	admin := f.admin(t)
	// Two rules share their creation time: the ID breaks the tie.
	f.asApp(t, `INSERT INTO arb.notify_rules (target, preset_version, requested_quote, metric, threshold, created_at)
		SELECT 'channel', 'demo-preset-1', '100', 'return_pct', 1, now() - (i / 2) * interval '1 microsecond' FROM generate_series(1, 5) AS i`)
	f.createRule(t, f.member(t, access.GrantBot))
	seen := map[string]bool{}
	next, pages := "", 0
	for {
		page := call[rulesJSON](t, f, admin, "GET", "/v1/admin/rules?limit=2&after="+next, nil, 200)
		pages++
		for _, r := range page.Rules {
			if seen[r.RuleID] {
				t.Fatalf("rule %s twice", r.RuleID)
			}
			seen[r.RuleID] = true
		}
		if page.Next == nil {
			break
		}
		next = *page.Next
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("%d rules on %d pages", len(seen), pages)
	}
	call[any](t, f, admin, "GET", "/v1/admin/rules?after=x", nil, 400)
	call[any](t, f, admin, "GET", "/v1/admin/rules?limit=1000", nil, 400)
}

func TestChangeLimit(t *testing.T) {
	f := newFixtureWith(t, func(c *Config) { c.ChangeLimit = nil }) // the default
	m, other := f.member(t, access.GrantBot), f.member(t, access.GrantBot)
	for range 10 {
		f.createRule(t, m)
	}
	// A refused body costs nothing; a well-formed change does.
	call[any](t, f, m, "POST", "/v1/rules", "{}", 400)
	w := f.do(t, m, "POST", "/v1/rules", newRule())
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("change 11: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	f.createRule(t, other)
	// Unlinking stays possible: 404 because nothing is linked.
	call[any](t, f, m, "DELETE", "/v1/telegram/binding", nil, 404)
}

// TestUnlinkingWithoutRequestsLeft: neither the user's nor the admin's way
// to end a binding counts as a request.
func TestUnlinkingWithoutRequestsLeft(t *testing.T) {
	f := newFixture(t)
	m, admin := f.member(t, access.GrantBot), f.admin(t)
	f.handler = access.Handler(access.HTTPConfig{
		Service: f.access, InsecureCookies: true, RequestLimit: access.NewLimiter(time.Hour, 1),
	}, f.api.Routes()...)
	for _, u := range []caller{m, admin} {
		call[any](t, f, u, "GET", "/v1/rules", nil, 200)
		call[any](t, f, u, "GET", "/v1/rules", nil, 429)
	}
	call[any](t, f, m, "GET", "/v1/telegram/binding", nil, 200)
	call[any](t, f, m, "DELETE", "/v1/telegram/binding", nil, 404)
	call[any](t, f, admin, "DELETE", "/v1/admin/users/"+m.id.String()+"/telegram", nil, 404)
}
