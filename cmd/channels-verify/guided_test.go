package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

func testClient(t *testing.T, url string) *telegram.Client {
	t.Helper()
	c, err := telegram.NewClient(telegram.Config{Token: testToken, APIURL: url, ErrorsHandler: telegram.NewErrorsHandler(slog.Default())})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The run starts only when nobody but the owner, the bot and the test
// account is in the channel.
func TestExpectedMembers(t *testing.T) {
	const channel, account, stranger = -1001, 42, 43
	for _, tc := range []struct {
		name    string
		members map[int64]string
		ok      bool
	}{
		{"empty", nil, true},
		{"the account is a member", map[int64]string{account: "member"}, true},
		{"the account was removed", map[int64]string{account: "kicked"}, true},
		{"a stranger", map[int64]string{stranger: "member"}, false},
		{"the account and a stranger", map[int64]string{account: "member", stranger: "member"}, false},
		{"the account is the owner", map[int64]string{account: "creator"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := telegramtest.New()
			server := httptest.NewServer(fake)
			defer server.Close()
			for id, status := range tc.members {
				fake.SetMember(channel, id, status)
			}
			if tc.name == "empty" { // one failed count is repeated
				fake.Queue(telegramtest.Fault{Method: "getChatMemberCount", Status: http.StatusBadGateway})
			}
			live := &liveEnv{token: testToken, channel: channel, account: account, apiURL: server.URL}
			if err := expectedMembers(t.Context(), testClient(t, server.URL), live); (err == nil) != tc.ok {
				t.Errorf("error %v", err)
			}
		})
	}
}

// A tap tells which alert a call carried and whether it was accepted.
func TestTap(t *testing.T) {
	fake := telegramtest.New()
	server := httptest.NewServer(fake)
	defer server.Close()
	own, err := newTap(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	bot, start := testClient(t, own.url), time.Now()
	fake.Queue(telegramtest.Fault{Method: "sendMessage", Status: http.StatusTooManyRequests, RetryAfter: 1})
	if _, err := bot.SendMessage(t.Context(), 42, "alert\nref D7"); err == nil {
		t.Fatal("the refused send succeeded")
	}
	for _, text := range []string{"alert\nref D7", "alert\nref D70", "a reply"} {
		if _, err := bot.SendMessage(t.Context(), 42, text); err != nil {
			t.Fatal(err)
		}
	}
	g := &guide{first: own, second: &tap{}}
	if calls, accepted := g.carried(7); calls != 2 || accepted != 1 {
		t.Errorf("D7: %d calls, %d accepted, want 2 and 1", calls, accepted)
	}
	if n := own.sends(start); n != 4 {
		t.Errorf("%d sends, want 4", n)
	}
	if n := own.sends(time.Now()); n != 0 {
		t.Errorf("%d sends after the last one", n)
	}
}

// The instructions hold links, so only the owner of the run may read them.
func TestInstruct(t *testing.T) {
	file := filepath.Join(t.TempDir(), "instructions")
	g := &guide{live: &liveEnv{instructions: file}}
	for _, text := range []string{"the first, longer step", "the second"} {
		if err := g.instruct(text); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(file)
		if err != nil || string(raw) != text+"\n" {
			t.Fatalf("read %q, error %v", raw, err)
		}
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, error %v", info.Mode(), err)
	}
}

func TestNamesRights(t *testing.T) {
	for reason, want := range map[string]bool{
		"rejected: Bad Request: not enough rights to restrict/unrestrict chat member": true,
		"rejected: Bad Request: CHAT_ADMIN_REQUIRED":                                  true,
		"forbidden: Forbidden: bot is not a member of the channel chat":               true,
		"unknown: transport error after the request was written":                      false,
		"": false,
	} {
		if got := namesRights(reason); got != want {
			t.Errorf("namesRights(%q) = %t", reason, got)
		}
	}
}

func TestActions(t *testing.T) {
	if got, want := actions("Open it.", "Save."), "1) Open it.\n2) Save."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// After a failure the person reads what to put back; run.sh looks for the
// prefix.
func TestEnd(t *testing.T) {
	for _, tc := range []struct {
		name, restore string
		failed        bool
		want          string
	}{
		{"passed", "", false, "The run has ended. There is nothing to do in Telegram.\n"},
		{"failed with nothing to restore", "", true, "The run has ended. There is nothing to do in Telegram.\n"},
		{"failed", makePrivate, true, "RESTORE IN TELEGRAM: " + makePrivate + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &guide{live: &liveEnv{instructions: filepath.Join(t.TempDir(), "instructions")}, restore: tc.restore}
			if err := g.end(tc.failed); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(g.live.instructions)
			if err != nil || string(got) != tc.want {
				t.Errorf("got %q, error %v; want %q", got, err, tc.want)
			}
		})
	}
}
