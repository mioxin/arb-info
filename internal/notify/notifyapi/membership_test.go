package notifyapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mioxin/arb-info/internal/access"
)

const (
	joinPath    = "/v1/telegram/channel/join"
	channelPath = "/v1/admin/telegram/channel"
	membersPath = "/v1/admin/telegram/members"
	testInvite  = "https://t.me/+private"
)

type membersJSON struct {
	Members []memberJSON `json:"members"`
	Next    *string      `json:"next"`
}

func (f *fixture) setChannel(t *testing.T, admin caller, id any) channelJSON {
	t.Helper()
	return call[channelJSON](t, f, admin, "PUT", channelPath, object{"channel_chat_id": id}, 200)
}

// checkRights records a rights check of the configured channel, as the
// notifier does.
func (f *fixture) checkRights(t *testing.T, ok bool) {
	t.Helper()
	f.asNotifier(t, `UPDATE arb.telegram_settings SET rights_ok = $1, rights_checked_at = clock_timestamp()`, ok)
}

func (f *fixture) setMembership(t *testing.T, c caller, state string) {
	t.Helper()
	f.asNotifier(t, `UPDATE arb.channel_memberships SET state = $2, invite_link = $3, link_expires_at = now() + interval '1 day',
		last_error = 'sanitized reason' WHERE user_id = $1 AND state <> 'removed'`, c.id, state, testInvite)
}

func TestJoinChannel(t *testing.T) {
	f := newFixture(t)
	admin, m := f.admin(t), f.member(t, access.GrantChannel)
	if s := call[membershipJSON](t, f, m, "GET", joinPath, nil, 200); s.State != "none" {
		t.Fatalf("before the request: %+v", s)
	}
	refused := func(reason string) {
		t.Helper()
		if w := f.do(t, m, "POST", joinPath, nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reason) {
			t.Fatalf("%d %s, want 409 with %q", w.Code, w.Body, reason)
		}
	}
	refused("no Telegram channel")
	f.setChannel(t, admin, -1001)
	refused("link your Telegram account")
	account := f.bind(t, m)
	f.asNotifier(t, `UPDATE arb.telegram_bindings SET state = 'blocked' WHERE user_id = $1`, m.id)
	refused("link your Telegram account")
	f.asNotifier(t, `UPDATE arb.telegram_bindings SET state = 'active' WHERE user_id = $1`, m.id)
	f.checkRights(t, true)

	if s := call[membershipJSON](t, f, m, "POST", joinPath, nil, 201); s.State != "link_requested" || *s.TelegramUserID != account || s.InviteLink != nil {
		t.Fatalf("requested: %+v", s)
	}
	// Repeating the request returns the open one, also while the bot lacks
	// its rights.
	call[membershipJSON](t, f, m, "POST", joinPath, nil, 200)
	f.checkRights(t, false)
	if s := call[membershipJSON](t, f, m, "POST", joinPath, nil, 200); s.State != "link_requested" {
		t.Fatalf("open request without rights: %+v", s)
	}
	f.checkRights(t, true)

	// The link is shown to its user while it is issued, and to nobody else.
	f.setMembership(t, m, "link_issued")
	if s := call[membershipJSON](t, f, m, "GET", joinPath, nil, 200); s.InviteLink == nil || *s.InviteLink != testInvite || s.LinkExpiresAt == nil || *s.LastError != "sanitized reason" {
		t.Fatalf("issued: %+v", s)
	}
	other := f.member(t, access.GrantChannel)
	for _, c := range []struct {
		caller
		path string
	}{{admin, membersPath}, {admin, joinPath}, {other, joinPath}} {
		if w := f.do(t, c.caller, "GET", c.path, nil); w.Code != 200 || strings.Contains(w.Body.String(), testInvite) || strings.Contains(w.Body.String(), "invite_link\":\"") {
			t.Fatalf("%s shows the invite link: %s", c.path, w.Body)
		}
	}
	f.setMembership(t, m, "member")
	if s := call[membershipJSON](t, f, m, "POST", joinPath, nil, 200); s.State != "member" || s.InviteLink != nil {
		t.Fatalf("member: %+v", s)
	}

	// A removal has to finish before a new request.
	for _, state := range []string{"removing", "revoke_failed"} {
		f.setMembership(t, m, state)
		refused("still being removed")
	}
	f.setMembership(t, m, "removed")
	if s := call[membershipJSON](t, f, m, "GET", joinPath, nil, 200); s.State != "removed" {
		t.Fatalf("removed: %+v", s)
	}
	call[membershipJSON](t, f, m, "POST", joinPath, nil, 201)
	// So does the membership of a previous account.
	f.bind(t, m)
	refused("still being removed")

	f.wantAudits(t, m.id.String(), map[string]int{"channel.join_request": 2})
	if d := f.audits(t, "channel.join_request", m.id.String())[0]; d["channel_chat_id"] != -1001.0 {
		t.Fatalf("audit detail %v", d)
	}
}

// TestJoinNeedsConfirmedRights: a request for a channel the bot was not
// confirmed in opens no membership, so a mistyped channel stays
// correctable.
func TestJoinNeedsConfirmedRights(t *testing.T) {
	f := newFixture(t)
	admin, m := f.admin(t), f.member(t, access.GrantChannel)
	f.bind(t, m)
	refused := func(when string) {
		t.Helper()
		w := f.do(t, m, "POST", joinPath, nil)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not ready yet") {
			t.Fatalf("%s: %d %s", when, w.Code, w.Body)
		}
	}
	f.setChannel(t, admin, -1001)
	refused("never checked")
	f.checkRights(t, false)
	refused("check failed")
	f.checkRights(t, true)
	f.setChannel(t, admin, -1002)
	refused("checked for the previous channel")
	if n := f.count(t, `SELECT count(*) FROM arb.channel_memberships`); n != 0 {
		t.Fatalf("%d memberships opened", n)
	}
	f.checkRights(t, true)
	call[any](t, f, m, "POST", joinPath, nil, 201)
}

// TestJoinWithAnAccountOfAnotherUser: the account's old membership, under
// its previous user, blocks the new user until it is removed.
func TestJoinWithAnAccountOfAnotherUser(t *testing.T) {
	f := newFixture(t)
	admin, first, second := f.admin(t), f.member(t, access.GrantChannel), f.member(t, access.GrantChannel)
	f.setChannel(t, admin, -1001)
	f.checkRights(t, true)
	account := f.bind(t, first)
	call[any](t, f, first, "POST", joinPath, nil, 201)
	call[any](t, f, first, "DELETE", "/v1/telegram/binding", nil, 204)
	f.bind(t, second)
	f.asNotifier(t, `UPDATE arb.telegram_bindings SET telegram_user_id = $2, chat_id = $2 WHERE user_id = $1`, second.id, account)
	w := f.do(t, second, "POST", joinPath, nil)
	if w.Code != http.StatusConflict || strings.Contains(w.Body.String(), first.name) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.setMembership(t, first, "removed")
	call[any](t, f, second, "POST", joinPath, nil, 201)
}

func TestConcurrentJoinsOpenOneMembership(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantChannel)
	f.setChannel(t, f.admin(t), -1001)
	f.checkRights(t, true)
	f.bind(t, m)
	if got := parallel(8, func() int { return f.do(t, m, "POST", joinPath, nil).Code }); got[201] != 1 || got[200] != 7 {
		t.Fatalf("statuses %v, want 1x201 and 7x200", got)
	}
	f.wantAudits(t, m.id.String(), map[string]int{"channel.join_request": 1})
}

func TestMemberList(t *testing.T) {
	f := newFixture(t)
	admin := f.admin(t)
	f.setChannel(t, admin, -1001)
	f.checkRights(t, true)
	var names []string
	for range 3 {
		m := f.member(t, access.GrantChannel)
		f.bind(t, m)
		call[any](t, f, m, "POST", joinPath, nil, 201)
		f.setMembership(t, m, "revoke_failed")
		names = append(names, m.name)
	}
	page := call[membersJSON](t, f, admin, "GET", membersPath+"?limit=2", nil, 200)
	if len(page.Members) != 2 || page.Next == nil || page.Members[0].Username != names[2] ||
		page.Members[0].State != "revoke_failed" || *page.Members[0].LastError != "sanitized reason" {
		t.Fatalf("first page %+v", page)
	}
	page = call[membersJSON](t, f, admin, "GET", membersPath+"?limit=2&after="+*page.Next, nil, 200)
	if len(page.Members) != 1 || page.Next != nil || page.Members[0].Username != names[0] {
		t.Fatalf("second page %+v", page)
	}
}
