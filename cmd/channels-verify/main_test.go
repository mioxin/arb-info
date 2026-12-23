package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

const testToken = "7000000001:synthetic-token-of-a-unit-test"

func TestParseOnly(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		live bool
		want []string
		ok   bool
	}{
		{"", false, nil, true},
		{"", true, nil, true},
		{"10, 13 ", false, []string{"10", "13"}, true},
		{"17", true, []string{"17"}, true},
		{"10", true, nil, false},
	} {
		got, err := parseOnly(tc.raw, tc.live)
		if (err == nil) != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("parseOnly(%q, %t) = %q, %v", tc.raw, tc.live, got, err)
		}
	}
}

func TestAllKnown(t *testing.T) {
	checks := []scenario{{result: result{Scenario: "10: bot rights"}}, {result: result{Scenario: "13: failover"}}}
	for _, tc := range []struct {
		only []string
		ok   bool
	}{
		{nil, true},
		{[]string{"13", "10"}, true},
		{[]string{"10", "1"}, false},
		{[]string{"10", ""}, false}, // a trailing comma
	} {
		if err := allKnown(tc.only, checks); (err == nil) != tc.ok {
			t.Errorf("allKnown(%q) = %v", tc.only, err)
		}
	}
}

func TestLoadLive(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const double, steps = "http://127.0.0.1:1", "/private/instructions"
	want := func(channel, account int64, url string, guided bool) *liveEnv {
		l := &liveEnv{tokenFile: file, token: testToken, channel: channel, account: account, apiURL: url, guided: guided}
		if guided {
			l.instructions = steps
		}
		return l
	}
	// The stand's own settings, which only a rehearsal uses.
	t.Setenv("TELEGRAM_BOT_TOKEN_FILE", file)
	t.Setenv("CHANNELS_TELEGRAM_URL", double)
	t.Setenv("CHANNELS_INSTRUCTIONS", steps)
	for _, tc := range []struct {
		name, live, file, channel, account string
		want                               *liveEnv
		ok                                 bool
	}{
		{"off", "", "", "", "", nil, true},
		{"a mistyped mode", "guide", file, "-1001", "42", nil, false},
		{"without an account", "1", file, "-1001", "", want(-1001, 0, telegram.DefaultAPIURL, false), true},
		{"with an account", "1", file, "-1001", "42", want(-1001, 42, telegram.DefaultAPIURL, false), true},
		{"guided", "guided", file, "-1001", "42", want(-1001, 42, telegram.DefaultAPIURL, true), true},
		{"guided without an account", "guided", file, "-1001", "", nil, false},
		{"a rehearsal", "rehearsal", "", "", "", want(rehearsalChannel, rehearsalAccount, double, true), true},
		{"a rehearsal with a real bot", "rehearsal", file, "", "", nil, false},
		{"a rehearsal with a real channel", "rehearsal", "", "-1001", "", nil, false},
		{"no token file", "1", "", "-1001", "", nil, false},
		{"a wrong path", "1", file + "-none", "-1001", "", nil, false},
		{"a user for the channel", "1", file, "1001", "", nil, false},
		{"a channel for the account", "1", file, "-1001", "-1002", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QA_TELEGRAM_LIVE", tc.live)
			t.Setenv("TELEGRAM_TEST_BOT_TOKEN_FILE", tc.file)
			t.Setenv("TELEGRAM_TEST_CHANNEL_ID", tc.channel)
			t.Setenv("TELEGRAM_TEST_ACCOUNT_ID", tc.account)
			got, err := loadLive()
			if (err == nil) != tc.ok || (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Errorf("got %v, error %v", got, err)
			}
		})
	}
}

// Updates queued before the live run are gone after dropQueued; a failure
// says so without the token.
func TestDropQueued(t *testing.T) {
	fake := telegramtest.New()
	server := httptest.NewServer(fake)
	defer server.Close()
	pending := func() string {
		resp, err := server.Client().Get(server.URL + "/bot" + testToken + "/getUpdates")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var answer struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
			t.Fatal(err)
		}
		return string(answer.Result)
	}
	fake.Update(json.RawMessage(`{"update_id":5}`))
	for _, fault := range []telegramtest.Fault{
		{Method: "deleteWebhook", Status: 401, Description: testToken},
		{Method: "deleteWebhook", Status: 500, Description: testToken},
	} {
		fake.Queue(fault)
		if err := dropQueued(t.Context(), testToken, server.URL); err == nil || strings.Contains(err.Error(), testToken) {
			t.Fatalf("a call refused with %d: %v", fault.Status, err)
		}
	}
	if got := pending(); got != `[{"update_id":5}]` {
		t.Fatalf("before the drop: %s", got)
	}
	if err := dropQueued(t.Context(), testToken, server.URL); err != nil {
		t.Fatal(err)
	}
	if got := pending(); got != "[]" {
		t.Fatalf("after the drop: %s", got)
	}
}

func TestReadStream(t *testing.T) {
	const (
		low = "snapshot epoch=1 cursor=4 signals=2 shown=2\n" +
			"change cursor=5 upsert episode=low revision=2\nchange cursor=6 withdraw episode=other revision=3\n"
		high = "snapshot epoch=1 cursor=9 signals=1 shown=1\nchange cursor=10 upsert episode=high revision=7\n"
	)
	for _, tc := range []struct {
		name, out string
		ok        bool
	}{
		{"complete", low + viewChangeLine + "\n" + high + revokedLines, true},
		{"no revocation", low + viewChangeLine + "\n" + high, false},
		{"no view change", low + revokedLines, false},
		{"no second snapshot", low + viewChangeLine + "\n" + revokedLines, false},
		{"a cursor gap", strings.Replace(low, "cursor=6", "cursor=7", 1) + viewChangeLine + "\n" + high + revokedLines, false},
		{"a change of the other view", low + viewChangeLine + "\n" + strings.Replace(high, "episode=high", "episode=low", 1) + revokedLines, false},
	} {
		first, second, err := readStream(tc.out, "low", "high")
		if (err == nil) != tc.ok || tc.ok && (first != 2 || second != 1) {
			t.Errorf("%s: %d and %d changes, error %v", tc.name, first, second, err)
		}
	}
}
