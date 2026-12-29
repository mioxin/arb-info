package notify

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

// The whole leader against the fake Bot API: a rejected token halts the
// sender at the start of the term; an admin's channel change re-runs the
// probe, which resumes it and checks the rights, without a restart; the
// poller hands a /start to the binding handler; and a consumed upsert is
// sent through the outbox.
func TestTelegramLeader(t *testing.T) {
	f := newFixture(t)
	js := natsFixture(t)
	fake := telegramtest.New()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	f.cfg.TelegramAPIURL, f.cfg.AllowInsecureAPIURL = server.URL, true
	f.cfg.SenderWorkers = 6
	f.cfg.WebBaseURL = "https://arb.example"
	f.cfg.BotTokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f.cfg.BotTokenFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake.Queue(telegramtest.Fault{Method: "getMe", Status: 401, Description: "Unauthorized"})
	f.execApp(t, `UPDATE arb.telegram_settings SET channel_chat_id = $1, updated_at = now()`, testChannel)
	r := runNotifier(t, f)
	settings := func() string {
		return f.value(t, `SELECT sender_state || ' ' || rights_ok::text FROM arb.telegram_settings`)
	}
	waitFor(t, 10*time.Second, "the rejected token halts the sender", func() bool { return settings() == "halted false" })
	f.execApp(t, `UPDATE arb.telegram_settings SET updated_at = now()`)
	waitFor(t, 10*time.Second, "the re-probe resumes the sender and checks the rights", func() bool { return settings() == "running true" })
	waitFor(t, 5*time.Second, "a successful long poll", func() bool {
		p := r.n.poller.Load()
		return p != nil && !p.LastPoll().IsZero()
	})

	user := f.user(t)
	account := newAccount()
	start, err := json.Marshal(map[string]any{"update_id": 1, "message": map[string]any{
		"message_id": 1, "date": time.Now().Unix(), "text": "/start " + f.bindingToken(t, user, 10*time.Minute),
		"chat": map[string]any{"id": account, "type": "private"},
		"from": map[string]any{"id": account, "is_bot": false, "first_name": "QA", "username": "qa"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	fake.Update(start)
	waitFor(t, 10*time.Second, "the /start binds the account", func() bool {
		return f.count(t, `SELECT count(*) FROM arb.telegram_bindings WHERE user_id = $1 AND telegram_user_id = $2 AND state = 'active'`, user, account) == 1
	})

	f.rule(t, user, "1", "0")
	time.Sleep(cacheReload + 500*time.Millisecond) // the rule cache sees the rule and the binding
	publish(t, js, markerEvent(t, 1), upsertEvent(t, "1", testEpisode, 1, "4", 0))
	waitFor(t, 10*time.Second, "the alert is sent", func() bool {
		return f.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE state = 'sent' AND chat_id = $1`, account) == 1
	})
	if r.n.stats.Terms.Load() != 1 {
		t.Fatal("the leader restarted")
	}
}

// Without a token file nothing is sent, and the admin sees the sender
// disabled.
func TestTelegramDisabled(t *testing.T) {
	f := newFixture(t)
	natsFixture(t)
	f.exec(t, `UPDATE arb.telegram_settings SET sender_state = 'running', rights_ok = true`)
	runNotifier(t, f)
	waitFor(t, 10*time.Second, "the sender is recorded as disabled", func() bool {
		return f.value(t, `SELECT sender_state || ' ' || rights_ok::text FROM arb.telegram_settings`) == "disabled false"
	})
}

func TestTelegramConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		vars  map[string]string
		valid bool
	}{
		{"token in the environment", map[string]string{"TELEGRAM_BOT_TOKEN": "inline"}, false},
		{"override without opt-in", map[string]string{"TELEGRAM_API_URL": "http://127.0.0.1:8081"}, false},
		{"non-loopback override", map[string]string{"TELEGRAM_API_URL": "http://example.invalid", "TELEGRAM_ALLOW_INSECURE_API_URL": "1"}, false},
		{"override with a path", map[string]string{"TELEGRAM_API_URL": "http://127.0.0.1:8081/x", "TELEGRAM_ALLOW_INSECURE_API_URL": "1"}, false},
		{"loopback name", map[string]string{"TELEGRAM_API_URL": "http://localhost:3000", "TELEGRAM_ALLOW_INSECURE_API_URL": "1"}, false},
		{"loopback override", map[string]string{"TELEGRAM_API_URL": "http://[::1]:3000", "TELEGRAM_ALLOW_INSECURE_API_URL": "1"}, true},
		{"worker count out of range", map[string]string{"TELEGRAM_BOT_TOKEN_FILE": "/run/secrets/bot", "WEB_BASE_URL": "https://arb.example", "SENDER_WORKERS": "9"}, false},
		{"token without a web URL", map[string]string{"TELEGRAM_BOT_TOKEN_FILE": "/run/secrets/bot"}, false},
		{"relative web URL", map[string]string{"TELEGRAM_BOT_TOKEN_FILE": "/run/secrets/bot", "WEB_BASE_URL": "/arb"}, false},
		{"configured", map[string]string{"TELEGRAM_BOT_TOKEN_FILE": "/run/secrets/bot", "WEB_BASE_URL": "https://arb.example", "SENDER_WORKERS": "4"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.vars["POSTGRES_DSN"] = "postgres://localhost/arb"
			tc.vars["NATS_URL"] = "nats://localhost"
			tc.vars["NATS_NKEY_SEED"] = "x"
			_, err := LoadConfig(func(k string) string { return tc.vars[k] })
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, err=%v", tc.valid, err)
			}
		})
	}
}

// The token file must hold a bot token; its content never reaches an
// error.
func TestReadTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("not-a-token-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{PostgresDSN: "postgres://localhost/arb", NATSURL: "nats://localhost", NATSSeed: "x", AckWait: DefaultAckWait,
		BotTokenFile: path, WebBaseURL: "https://arb.example"}
	_, err := New(t.Context(), cfg)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("token file error %v", err)
	}
}
