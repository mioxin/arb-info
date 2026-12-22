package notifyapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

func TestSetChannel(t *testing.T) {
	f := newFixture(t)
	admin := f.admin(t)
	c := call[channelJSON](t, f, admin, "GET", channelPath, nil, 200)
	if c.ChannelChatID != nil || c.SenderState != "disabled" || c.RightsOK || c.RightsCheckedAt != nil {
		t.Fatalf("initial %+v", c)
	}
	for _, bad := range []any{
		"", "{}", "null", `{"channel_chat_id": 5}`, `{"channel_chat_id": 0}`, `{"channel_chat_id": "-1001"}`,
		`{"channel_chat_id": -1.5}`, `{"channel_chat_id": -9007199254740992}`, `{"channel_chat_id": -1001, "rights_ok": true}`,
	} {
		if w := f.do(t, admin, "PUT", channelPath, bad); w.Code != http.StatusBadRequest {
			t.Errorf("body %v: %d", bad, w.Code)
		}
	}
	before := f.count(t, `SELECT count(*) FROM arb.access_audit WHERE action = 'channel.set'`)
	first := f.setChannel(t, admin, -1001)
	if first.ChannelChatID == nil || *first.ChannelChatID != -1001 {
		t.Fatalf("set %+v", first)
	}
	// The same channel is a no-op: updated_at is what the notifier watches.
	if again := f.setChannel(t, admin, -1001); !again.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("a no-op changed updated_at: %+v", again)
	}

	// The notifier's check shows while it is of this channel.
	f.asNotifier(t, `UPDATE arb.telegram_settings SET channel_title = 'Alerts', rights = '{"status": "administrator"}', rights_ok = true,
		rights_checked_at = clock_timestamp(), sender_state = 'halted', sender_error = 'token refused', sender_checked_at = now()`)
	c = call[channelJSON](t, f, admin, "GET", channelPath, nil, 200)
	if !c.RightsOK || *c.ChannelTitle != "Alerts" || !strings.Contains(string(c.Rights), "administrator") || c.SenderState != "halted" || *c.SenderError != "token refused" {
		t.Fatalf("checked %+v", c)
	}
	// Without open memberships the channel changes freely, and the old
	// channel's rights are not shown as the new one's.
	c = f.setChannel(t, admin, -1002)
	if *c.ChannelChatID != -1002 || c.RightsOK || c.ChannelTitle != nil || c.RightsCheckedAt != nil || c.SenderState != "halted" {
		t.Fatalf("changed %+v", c)
	}
	if c = f.setChannel(t, admin, nil); c.ChannelChatID != nil {
		t.Fatalf("cleared %+v", c)
	}
	if n := f.count(t, `SELECT count(*) FROM arb.access_audit WHERE action = 'channel.set'`) - before; n != 3 {
		t.Fatalf("%d channel.set audits, want 3", n)
	}
}

// TestChannelChangeWaitsForMembers: every state but removed blocks a
// change and a clear.
func TestChannelChangeWaitsForMembers(t *testing.T) {
	f := newFixture(t)
	admin, m := f.admin(t), f.member(t, access.GrantChannel)
	f.setChannel(t, admin, -1001)
	f.checkRights(t, true)
	f.bind(t, m)
	call[any](t, f, m, "POST", joinPath, nil, 201)
	for _, state := range []string{"link_requested", "link_issued", "member", "removing", "revoke_failed"} {
		f.setMembership(t, m, state)
		for _, id := range []any{-1002, nil} {
			w := f.do(t, admin, "PUT", channelPath, object{"channel_chat_id": id})
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "still has members") {
				t.Fatalf("change to %v with a %s row: %d %s", id, state, w.Code, w.Body)
			}
		}
		if c := f.setChannel(t, admin, -1001); *c.ChannelChatID != -1001 {
			t.Fatalf("the same channel with a %s row: %+v", state, c)
		}
	}
	// Also when an operator cleared the channel behind the API.
	f.asApp(t, `UPDATE arb.telegram_settings SET channel_chat_id = NULL`)
	call[any](t, f, admin, "PUT", channelPath, object{"channel_chat_id": -1002}, 409)
	f.setMembership(t, m, "removed")
	f.setChannel(t, admin, -1002)
}

// blocked starts do and checks that it waits for a lock; the returned
// function gives its response once the lock is gone.
func blocked(t *testing.T, do func() *httptest.ResponseRecorder) func() *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- do() }()
	select {
	case w := <-done:
		t.Fatalf("did not wait for the settings lock: %d %s", w.Code, w.Body)
	case <-time.After(300 * time.Millisecond):
	}
	return func() *httptest.ResponseRecorder { return <-done }
}

// TestChannelChangeAfterConcurrentJoin holds a join open before its commit:
// the change waits for it and is refused.
func TestChannelChangeAfterConcurrentJoin(t *testing.T) {
	f := newFixture(t)
	admin, m := f.admin(t), f.member(t, access.GrantChannel)
	f.setChannel(t, admin, -1001)
	account := f.bind(t, m)
	tx, err := f.app.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	q := notifyapidb.New(tx)
	if _, err := q.ShareChannelForJoin(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertMembership(t.Context(), notifyapidb.InsertMembershipParams{UserID: m.id, TelegramUserID: account}); err != nil {
		t.Fatal(err)
	}
	change := blocked(t, func() *httptest.ResponseRecorder {
		return f.do(t, admin, "PUT", channelPath, object{"channel_chat_id": -1002})
	})
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := change(); w.Code != http.StatusConflict {
		t.Fatalf("change behind a join: %d %s", w.Code, w.Body)
	}
}

// TestJoinAfterConcurrentChannelChange holds a change open before its
// commit: the join waits and is refused, because the new channel is not
// checked yet, or there is none.
func TestJoinAfterConcurrentChannelChange(t *testing.T) {
	for _, tt := range []struct {
		name   string
		to     pgtype.Int8
		reason string
	}{
		{"changed", pgtype.Int8{Int64: -1002, Valid: true}, "not ready yet"},
		{"cleared", pgtype.Int8{}, "no Telegram channel"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			admin, m := f.admin(t), f.member(t, access.GrantChannel)
			f.setChannel(t, admin, -1001)
			f.checkRights(t, true)
			f.bind(t, m)
			tx, err := f.app.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			q := notifyapidb.New(tx)
			if _, err := q.LockChannelForChange(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := q.SetChannel(t.Context(), notifyapidb.SetChannelParams{ChannelChatID: tt.to, UpdatedBy: admin.id}); err != nil {
				t.Fatal(err)
			}
			join := blocked(t, func() *httptest.ResponseRecorder { return f.do(t, m, "POST", joinPath, nil) })
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if w := join(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), tt.reason) {
				t.Fatalf("join behind a change: %d %s", w.Code, w.Body)
			}
		})
	}
}

// TestChannelChangeOutdatesAConcurrentCheck: the notifier stores a check
// of the old channel while the change, begun earlier, waits for the row.
// That check must not pass for the new channel.
func TestChannelChangeOutdatesAConcurrentCheck(t *testing.T) {
	f := newFixture(t)
	admin := f.admin(t)
	f.setChannel(t, admin, -1001)
	tx, err := f.notifier.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `UPDATE arb.telegram_settings SET rights_ok = true`); err != nil {
		t.Fatal(err)
	}
	change := blocked(t, func() *httptest.ResponseRecorder {
		return f.do(t, admin, "PUT", channelPath, object{"channel_chat_id": -1002})
	})
	if _, err := tx.Exec(t.Context(), `UPDATE arb.telegram_settings SET rights_checked_at = clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := change(); w.Code != http.StatusOK {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	if c := call[channelJSON](t, f, admin, "GET", channelPath, nil, 200); *c.ChannelChatID != -1002 || c.RightsOK || c.RightsCheckedAt != nil {
		t.Fatalf("the old channel's check passes for the new one: %+v", c)
	}
}

// TestChannelChangeRacesJoins runs both requests at once, repeatedly:
// exactly one of them succeeds.
func TestChannelChangeRacesJoins(t *testing.T) {
	f := newFixture(t)
	admin, m := f.admin(t), f.member(t, access.GrantChannel)
	f.bind(t, m)
	outcomes := map[string]int{}
	for i := range 40 {
		f.asNotifier(t, `DELETE FROM arb.channel_memberships`)
		f.setChannel(t, admin, -1001)
		f.checkRights(t, true)
		var change, join *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Go(func() { change = f.do(t, admin, "PUT", channelPath, object{"channel_chat_id": -1002}) })
		wg.Go(func() { join = f.do(t, m, "POST", joinPath, nil) })
		wg.Wait()
		switch {
		case change.Code == http.StatusConflict && join.Code == http.StatusCreated:
			outcomes["join first"]++
		case change.Code == http.StatusOK && join.Code == http.StatusConflict:
			outcomes["change first"]++
		default:
			t.Fatalf("round %d: change %d, join %d %s", i, change.Code, join.Code, join.Body)
		}
	}
	t.Logf("outcomes: %v", outcomes)
}
