package notifyapi

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/access"
)

type issuedJSON struct {
	Link      string    `json:"link"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TestBindingLink checks that the token leaves only in the response and is
// one the notifier can redeem.
func TestBindingLink(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	issued := call[issuedJSON](t, f, m, "POST", "/v1/telegram/binding", nil, 201)
	token, ok := strings.CutPrefix(issued.Link, "https://t.me/"+testBot+"?start=")
	if !ok || !strings.HasPrefix(token, access.BindingPrefix) || len(token) > 64 {
		t.Fatal("unexpected link form") // the link is a secret: it is not printed
	}
	if left := time.Until(issued.ExpiresAt); left < 9*time.Minute || left > 11*time.Minute {
		t.Fatalf("the link expires in %v", left)
	}
	sum := sha256.Sum256([]byte(token))
	var expires time.Time
	if err := f.notifier.QueryRow(context.Background(), `SELECT expires_at FROM arb.telegram_binding_tokens
		WHERE token_hash = $1 AND user_id = $2 AND consumed_at IS NULL`, sum[:], m.id).Scan(&expires); err != nil || !expires.Equal(issued.ExpiresAt) {
		t.Fatalf("stored token: %v, %v", expires, err)
	}
	f.wantAudits(t, m.id.String(), map[string]int{"telegram.bind_token": 1})
	if n := f.count(t, `SELECT count(*) FROM arb.access_audit WHERE detail::text LIKE '%arbt\_%' OR target LIKE '%arbt\_%'`); n != 0 {
		t.Fatal("the audit holds a binding token")
	}
	if strings.Contains(f.logs.String(), access.BindingPrefix) {
		t.Fatal("the log holds a binding token")
	}
}

func TestBindingLinkUnavailableWithoutBotUsername(t *testing.T) {
	f := newFixtureWith(t, func(c *Config) { c.BotUsername = "" })
	m := f.member(t, access.GrantBot)
	w := f.do(t, m, "POST", "/v1/telegram/binding", nil)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not configured") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if n := f.count(t, `SELECT count(*) FROM arb.telegram_binding_tokens`); n != 0 {
		t.Fatal("a token was stored")
	}
	call[bindingJSON](t, f, m, "GET", "/v1/telegram/binding", nil, 200)
}

func TestBindingLimit(t *testing.T) {
	f := newFixtureWith(t, func(c *Config) { c.BindingLimit = nil }) // the default
	m := f.member(t, access.GrantBot)
	for range 5 {
		call[issuedJSON](t, f, m, "POST", "/v1/telegram/binding", nil, 201)
	}
	w := f.do(t, m, "POST", "/v1/telegram/binding", nil)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("link 6: %d", w.Code)
	}
	call[issuedJSON](t, f, f.member(t, access.GrantBot), "POST", "/v1/telegram/binding", nil, 201)
}

func TestBindingStatusAndUnlink(t *testing.T) {
	f := newFixture(t)
	m, other := f.member(t, access.GrantBot), f.member(t, access.GrantBot)
	if b := call[bindingJSON](t, f, m, "GET", "/v1/telegram/binding", nil, 200); b.State != "none" || b.TelegramUserID != nil {
		t.Fatalf("before binding: %+v", b)
	}
	account := f.bind(t, m)
	otherAccount := f.bind(t, other)
	b := call[bindingJSON](t, f, m, "GET", "/v1/telegram/binding", nil, 200)
	if b.State != "active" || *b.TelegramUserID != account || *b.TelegramUsername != "tg_name" || b.BoundAt == nil {
		t.Fatalf("bound: %+v", b)
	}
	f.asNotifier(t, `UPDATE arb.telegram_bindings SET state = 'blocked' WHERE user_id = $1`, m.id)
	if b := call[bindingJSON](t, f, m, "GET", "/v1/telegram/binding", nil, 200); b.State != "blocked" || *b.TelegramUserID != account {
		t.Fatalf("blocked: %+v", b)
	}
	// Unlinking works without the grant and ends the unredeemed links.
	call[issuedJSON](t, f, m, "POST", "/v1/telegram/binding", nil, 201)
	call[issuedJSON](t, f, other, "POST", "/v1/telegram/binding", nil, 201)
	f.revoke(t, m, access.GrantBot)
	call[any](t, f, m, "DELETE", "/v1/telegram/binding", nil, 204)
	call[any](t, f, m, "DELETE", "/v1/telegram/binding", nil, 404)
	if b := call[bindingJSON](t, f, m, "GET", "/v1/telegram/binding", nil, 200); b.State != "none" || b.TelegramUserID != nil {
		t.Fatalf("after unlinking: %+v", b)
	}
	if n := f.count(t, `SELECT count(*) FROM arb.telegram_binding_tokens WHERE user_id = $1`, m.id); n != 0 {
		t.Fatalf("%d unredeemed links survived the unlink", n)
	}
	if n := f.count(t, `SELECT count(*) FROM arb.telegram_binding_tokens WHERE user_id = $1`, other.id); n != 1 {
		t.Fatal("another user's link was deleted")
	}
	if b := call[bindingJSON](t, f, other, "GET", "/v1/telegram/binding", nil, 200); *b.TelegramUserID != otherAccount {
		t.Fatalf("another user's binding: %+v", b)
	}
	f.wantAudits(t, m.id.String(), map[string]int{"telegram.unbind": 1})
}

// TestUnbindEndsAnUnusedLink: a leaked link of a user without a binding
// can be ended too.
func TestUnbindEndsAnUnusedLink(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	call[issuedJSON](t, f, m, "POST", "/v1/telegram/binding", nil, 201)
	call[any](t, f, m, "DELETE", "/v1/telegram/binding", nil, 204)
	if n := f.count(t, `SELECT count(*) FROM arb.telegram_binding_tokens WHERE user_id = $1`, m.id); n != 0 {
		t.Fatalf("%d links survived", n)
	}
	call[any](t, f, m, "DELETE", "/v1/telegram/binding", nil, 404)
	d := f.audits(t, "telegram.unbind", m.id.String())
	if len(d) != 1 || d[0]["links_ended"] != 1.0 || d[0]["telegram_user_id"] != nil {
		t.Fatalf("audit %v", d)
	}
}

// TestAdminUnbindsADisabledUser: the account is free for another user
// afterwards.
func TestAdminUnbindsADisabledUser(t *testing.T) {
	f := newFixture(t)
	admin, gone, next := f.admin(t), f.member(t, access.GrantBot), f.member(t, access.GrantBot)
	account := f.bind(t, gone)
	f.asApp(t, `UPDATE arb.users SET disabled_at = now() WHERE user_id = $1`, gone.id)
	at := "/v1/admin/users/" + gone.id.String() + "/telegram"
	call[any](t, f, admin, "DELETE", at, nil, 204)
	call[any](t, f, admin, "DELETE", at, nil, 404)
	d := f.audits(t, "telegram.unbind", gone.id.String())
	if len(d) != 1 || d[0]["telegram_user_id"] != float64(account) {
		t.Fatalf("audit %v", d)
	}
	if n := f.count(t, `SELECT count(*) FROM arb.access_audit
		WHERE action = 'telegram.unbind' AND target = $1 AND actor_user_id = $2`, gone.id.String(), admin.id); n != 1 {
		t.Fatal("the admin is not the actor")
	}
	// The unique index on active accounts now admits the next user.
	f.asNotifier(t, `INSERT INTO arb.telegram_bindings (user_id, telegram_user_id, chat_id, state) VALUES ($1, $2, $2, 'active')`, next.id, account)
	if b := call[bindingJSON](t, f, next, "GET", "/v1/telegram/binding", nil, 200); b.State != "active" || *b.TelegramUserID != account {
		t.Fatalf("next user's binding: %+v", b)
	}
}
