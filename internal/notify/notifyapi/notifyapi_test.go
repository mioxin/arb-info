package notifyapi

import (
	"net/http"
	"testing"

	"github.com/mioxin/arb-info/internal/access"
)

func TestNewValidatesBotUsername(t *testing.T) {
	topo := demoTopology(t)
	for name, ok := range map[string]bool{
		"": true, "arb_test_bot": true, "ArbBot": true,
		"@arb_test_bot": false, "abot": false, "1arb_bot": false, "arb-bot": false, "arb_bot?start=x": false,
		"https://t.me/arb_bot": false, "arb_bot\n": false, "a12345678901234567890123456789012": false,
	} {
		if _, err := New(Config{Topology: topo, BotUsername: name}); (err == nil) != ok {
			t.Errorf("bot username %q: %v, want accepted %v", name, err, ok)
		}
	}
}

// TestAuthorization calls every endpoint with every kind of credential.
func TestAuthorization(t *testing.T) {
	f := newFixture(t)
	bare := f.member(t)
	granted := f.member(t, access.GrantAPI, access.GrantBot, access.GrantChannel)
	reader := f.key(t, granted, access.ScopeRead)
	writer := f.key(t, granted, access.ScopeRead, access.ScopeSettings)
	admin := f.admin(t) // without grants: the role alone opens the admin side
	f.bind(t, granted)
	rule := "/v1/rules/" + f.createRule(t, granted).RuleID
	shared := "/v1/admin/rules/" + call[ruleJSON](t, f, admin, "POST", "/v1/admin/rules", newRule(), 201).RuleID
	const missing = "00000000-0000-4000-8000-000000000000"
	channel := object{"channel_chat_id": -1001}

	callers := []struct {
		name string
		caller
	}{{"anonymous", caller{}}, {"bare", bare}, {"reader", reader}, {"writer", writer}, {"granted", granted}, {"admin", admin}}
	// The statuses are in the order of callers.
	for _, tt := range []struct {
		method, path string
		body         any
		want         [6]int
	}{
		{"GET", "/v1/telegram/binding", nil, [6]int{401, 200, 403, 403, 200, 200}},
		{"POST", "/v1/telegram/binding", nil, [6]int{401, 403, 403, 403, 201, 403}},
		{"DELETE", "/v1/telegram/channel/join", nil, [6]int{405, 405, 405, 405, 405, 405}},
		{"GET", "/v1/telegram/channel/join", nil, [6]int{401, 200, 403, 403, 200, 200}},
		{"POST", "/v1/telegram/channel/join", nil, [6]int{401, 403, 403, 403, 409, 403}},
		{"GET", "/v1/rules", nil, [6]int{401, 200, 403, 200, 200, 200}},
		{"POST", "/v1/rules", newRule(), [6]int{401, 403, 403, 201, 201, 403}},
		{"PUT", rule, newRule(), [6]int{401, 403, 403, 200, 200, 403}},
		{"DELETE", "/v1/rules/" + missing, nil, [6]int{401, 404, 403, 404, 404, 404}},
		{"GET", "/v1/deliveries", nil, [6]int{401, 200, 403, 200, 200, 200}},
		{"GET", "/v1/admin/rules", nil, [6]int{401, 403, 403, 403, 403, 200}},
		{"POST", "/v1/admin/rules", newRule(), [6]int{401, 403, 403, 403, 403, 201}},
		{"PUT", shared, newRule(), [6]int{401, 403, 403, 403, 403, 200}},
		{"DELETE", shared, nil, [6]int{401, 403, 403, 403, 403, 204}},
		{"GET", "/v1/admin/telegram/channel", nil, [6]int{401, 403, 403, 403, 403, 200}},
		{"PUT", "/v1/admin/telegram/channel", channel, [6]int{401, 403, 403, 403, 403, 200}},
		{"GET", "/v1/admin/telegram/members", nil, [6]int{401, 403, 403, 403, 403, 200}},
		{"GET", "/v1/admin/deliveries", nil, [6]int{401, 403, 403, 403, 403, 200}},
		{"DELETE", "/v1/admin/users/" + bare.id.String() + "/telegram", nil, [6]int{401, 403, 403, 403, 403, 404}},
		{"DELETE", "/v1/admin/users/x/telegram", nil, [6]int{401, 403, 403, 403, 403, 404}},
		{"DELETE", "/v1/telegram/binding", nil, [6]int{401, 404, 403, 403, 204, 404}},
	} {
		for i, c := range callers {
			if w := f.do(t, c.caller, tt.method, tt.path, tt.body); w.Code != tt.want[i] {
				t.Errorf("%s %s as %s: %d, want %d: %s", tt.method, tt.path, c.name, w.Code, tt.want[i], w.Body)
			}
		}
	}

	// An admin's key is a key: no admin endpoint takes it.
	keyed := f.key(t, f.user(t, access.RoleAdmin, access.GrantAPI), access.ScopeRead, access.ScopeSettings)
	if w := f.do(t, keyed, "GET", "/v1/admin/deliveries", nil); w.Code != http.StatusForbidden {
		t.Errorf("an admin's key read the admin deliveries: %d", w.Code)
	}
	if f.logs.Len() > 0 {
		t.Errorf("unexpected failures logged: %s", f.logs)
	}
}

// TestRoutesNeedAPrincipal calls a handler without the access checks.
func TestRoutesNeedAPrincipal(t *testing.T) {
	a, err := New(Config{Topology: demoTopology(t)})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{}
	for _, rt := range a.Routes() {
		f.handler = rt.Handler
		if w := f.do(t, caller{}, "GET", "/", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a principal: %d", rt.Pattern, w.Code)
		}
	}
}
