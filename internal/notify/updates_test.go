package notify

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

// accountSeq numbers fresh Telegram accounts, clear of fixture.user's.
var accountSeq atomic.Int64

func newAccount() int64 { return 2_000_000_000_000 + time.Now().UnixNano()%1e9*100 + accountSeq.Add(1) }

func private(account int64, token string) telegram.StartCommand {
	return telegram.StartCommand{ChatID: account, ChatType: "private", FromID: account, Username: "qa", Token: token}
}

// boundTo is the user's bound account, 0 for none.
func (h *tg) boundTo(t *testing.T, user pgtype.UUID) int64 {
	t.Helper()
	return h.count(t, `SELECT coalesce(max(telegram_user_id), 0) FROM arb.telegram_bindings
		WHERE user_id = $1 AND state = 'active'`, user)
}

// lastReply is the last text the bot sent to the chat.
func (h *tg) lastReply(chat int64) string {
	reply := ""
	for _, c := range h.fake.Calls() {
		if c.Method == "sendMessage" && c.ChatID == chat {
			reply = c.Text
		}
	}
	return reply
}

func (h *tg) audits(t *testing.T, action string, since time.Time) int64 {
	t.Helper()
	return h.appCount(t, `SELECT count(*) FROM arb.access_audit WHERE action = $1 AND at >= $2`, action, since)
}

func TestBindingRefusals(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	ctx := t.Context()
	user := f.user(t)
	before := h.boundTo(t, user)

	t.Run("group chat", func(t *testing.T) {
		account := newAccount()
		start := private(account, f.bindingToken(t, user, 10*time.Minute))
		start.ChatType, start.ChatID = "group", -42
		h.members.Start(ctx, start)
		if h.boundTo(t, user) != before || h.lastReply(-42) != "" {
			t.Fatal("a group-chat /start bound or answered")
		}
		start.ChatType, start.ChatID = "private", account+1 // from.id != chat.id
		h.members.Start(ctx, start)
		if h.boundTo(t, user) != before {
			t.Fatal("a /start from another account's chat bound")
		}
	})
	t.Run("expired token", func(t *testing.T) {
		account := newAccount()
		token := f.bindingToken(t, user, time.Minute)
		h.clock.Advance(2 * time.Minute)
		h.members.Start(ctx, private(account, token))
		if h.boundTo(t, user) != before || h.lastReply(account) != replyInvalidLink {
			t.Fatal("an expired token bound")
		}
	})
	t.Run("used token", func(t *testing.T) {
		token := f.bindingToken(t, user, 10*time.Minute)
		first, second := newAccount(), newAccount()
		h.members.Start(ctx, private(first, token))
		h.members.Start(ctx, private(second, token))
		if h.boundTo(t, user) != first || h.lastReply(second) != replyInvalidLink {
			t.Fatal("a used token bound again")
		}
		before = first
	})
	t.Run("account bound to another user", func(t *testing.T) {
		since := time.Now()
		other := f.user(t)
		taken := f.account(t, other)
		h.members.Start(ctx, private(taken, f.bindingToken(t, user, 10*time.Minute)))
		if h.boundTo(t, user) != before || h.boundTo(t, other) != taken || h.lastReply(taken) != replyBoundElsewhere {
			t.Fatal("an account bound to another user was taken over")
		}
		if h.audits(t, "telegram.bind_refused", since) != 1 {
			t.Fatal("refusal not audited")
		}
	})
}

// Two concurrent /start with one token bind once.
func TestBindingConcurrent(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	user := f.user(t)
	token := f.bindingToken(t, user, 10*time.Minute)
	accounts := []int64{newAccount(), newAccount()}
	var wg sync.WaitGroup
	for _, a := range accounts {
		wg.Go(func() { h.members.Start(t.Context(), private(a, token)) })
	}
	wg.Wait()
	bound := h.boundTo(t, user)
	linked := 0
	for _, a := range accounts {
		if h.lastReply(a) == replyLinked+h.value(t, `SELECT username FROM arb.users WHERE user_id = $1`, user) {
			linked++
		}
	}
	if (bound != accounts[0] && bound != accounts[1]) || linked != 1 {
		t.Fatalf("bound %d, %d confirmations", bound, linked)
	}
}

// Binding the same user to a new account replaces the old binding
// (audited), and the reconciler removes the old account from the channel.
func TestBindingReplaced(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	since := time.Now()
	user, old, _ := h.joined(t)
	fresh := newAccount()
	h.members.Start(t.Context(), private(fresh, f.bindingToken(t, user, 10*time.Minute)))
	if h.boundTo(t, user) != fresh || h.audits(t, "telegram.bind", since) != 1 {
		t.Fatal("binding not replaced and audited")
	}
	h.reconcile(t)
	if h.fake.Member(testChannel, old) != "left" ||
		h.value(t, `SELECT state FROM arb.channel_memberships WHERE telegram_user_id = $1`, old) != "removed" {
		t.Fatal("the old account stayed in the channel")
	}
}

// joined makes a user with the channel grant a confirmed channel member
// through the real flow: request, link, join request, approval.
func (h *tg) joined(t *testing.T) (pgtype.UUID, int64, int64) {
	t.Helper()
	h.channel(t)
	user := h.user(t)
	h.grant(t, user, "channel")
	account := h.account(t, user)
	h.execApp(t, `INSERT INTO arb.channel_memberships (user_id, telegram_user_id) VALUES ($1, $2)`, user, account)
	h.reconcile(t)
	link := h.value(t, `SELECT coalesce(invite_link, '') FROM arb.channel_memberships WHERE user_id = $1 AND state = 'link_issued'`, user)
	if link == "" {
		t.Fatal("no link issued")
	}
	h.members.JoinRequest(t.Context(), telegram.JoinRequest{ChatID: testChannel, FromID: account, InviteLink: link})
	id := h.count(t, `SELECT membership_id FROM arb.channel_memberships WHERE user_id = $1 AND state = 'member'`, user)
	if h.fake.Member(testChannel, account) != "member" {
		t.Fatal("join not approved")
	}
	return user, account, id
}

// issued makes a membership with an issued link for a new user, with or
// without the channel grant, and returns its account and link.
func (h *tg) issued(t *testing.T, granted bool) (pgtype.UUID, int64, string) {
	t.Helper()
	user := h.user(t)
	if granted {
		h.grant(t, user, "channel")
	}
	account := h.account(t, user)
	link := "https://t.me/+issued" + time.Now().Format("150405.000000000")
	h.execApp(t, `INSERT INTO arb.channel_memberships (user_id, telegram_user_id) VALUES ($1, $2)`, user, account)
	h.exec(t, `UPDATE arb.channel_memberships SET state = 'link_issued', invite_link = $2, link_expires_at = $3
		WHERE user_id = $1`, user, link, h.clock.Now().Add(time.Hour))
	return user, account, link
}

func TestJoinRequests(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	f.channel(t)
	ctx := t.Context()
	declined := func(chat, account int64) bool {
		for _, c := range h.fake.Calls() {
			if c.Method == "declineChatJoinRequest" && c.ChatID == chat && c.UserID == account {
				return true
			}
		}
		return false
	}
	_, account, link := h.issued(t, true)
	cases := []struct {
		name    string
		request telegram.JoinRequest
	}{
		{"wrong chat", telegram.JoinRequest{ChatID: testChannel - 1, FromID: account, InviteLink: link}},
		{"other account", telegram.JoinRequest{ChatID: testChannel, FromID: newAccount(), InviteLink: link}},
		{"other link", telegram.JoinRequest{ChatID: testChannel, FromID: account, InviteLink: link + "x"}},
	}
	_, ungranted, ungrantedLink := h.issued(t, false)
	cases = append(cases, struct {
		name    string
		request telegram.JoinRequest
	}{"no channel grant", telegram.JoinRequest{ChatID: testChannel, FromID: ungranted, InviteLink: ungrantedLink}})
	unboundUser, unbound, unboundLink := h.issued(t, true)
	f.execApp(t, `UPDATE arb.telegram_bindings SET state = 'revoked', updated_at = now() WHERE user_id = $1`, unboundUser)
	cases = append(cases, struct {
		name    string
		request telegram.JoinRequest
	}{"unbound user", telegram.JoinRequest{ChatID: testChannel, FromID: unbound, InviteLink: unboundLink}})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.members.JoinRequest(ctx, tc.request)
			if !declined(tc.request.ChatID, tc.request.FromID) || h.fake.Member(tc.request.ChatID, tc.request.FromID) != "left" {
				t.Fatal("not declined")
			}
		})
	}
	t.Run("matching", func(t *testing.T) {
		since := time.Now()
		h.members.JoinRequest(ctx, telegram.JoinRequest{ChatID: testChannel, FromID: account, InviteLink: link})
		if h.fake.Member(testChannel, account) != "member" ||
			h.value(t, `SELECT state FROM arb.channel_memberships WHERE telegram_user_id = $1`, account) != "member" ||
			h.audits(t, "channel.member.add", since) != 1 {
			t.Fatal("matching request not approved, recorded and audited")
		}
	})
}

// An untracked join is removed and audited; administrators are ignored.
func TestUntrackedJoin(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	f.channel(t)
	since := time.Now()
	stranger := newAccount()
	h.fake.SetMember(testChannel, stranger, telegram.StatusMember)
	h.members.MemberChanged(t.Context(), telegram.MemberChange{ChatID: testChannel, UserID: stranger,
		Old: telegram.Member{Status: telegram.StatusLeft}, New: telegram.Member{Status: telegram.StatusMember}})
	if h.fake.Member(testChannel, stranger) != "left" || h.audits(t, "channel.member.untracked_removed", since) != 1 {
		t.Fatal("untracked member not removed and audited")
	}
	admin := newAccount()
	h.members.MemberChanged(t.Context(), telegram.MemberChange{ChatID: testChannel, UserID: admin,
		New: telegram.Member{Status: telegram.StatusAdministrator}})
	if h.fake.Count("banChatMember") != 1 {
		t.Fatal("an administrator was removed")
	}
	// An admin demoting an untracked co-admin, or lifting a restriction,
	// is not a join.
	for _, old := range []string{telegram.StatusAdministrator, telegram.StatusRestricted} {
		account := newAccount()
		h.fake.SetMember(testChannel, account, telegram.StatusMember)
		h.members.MemberChanged(t.Context(), telegram.MemberChange{ChatID: testChannel, UserID: account,
			Old: telegram.Member{Status: old}, New: telegram.Member{Status: telegram.StatusMember}})
		if h.fake.Member(testChannel, account) != "member" || h.fake.Count("banChatMember") != 1 {
			t.Fatalf("a change from %s removed the account", old)
		}
	}
}

// An approval whose outcome is unknown is settled by getChatMember, at
// once or once the link expired; an account that never joined is removed
// at expiry. A confirmed member is never banned.
func TestLostApproval(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	f.channel(t)
	state := func(account int64) string {
		return h.value(t, `SELECT state FROM arb.channel_memberships WHERE telegram_user_id = $1`, account)
	}
	join := func(account int64, link string) {
		h.members.JoinRequest(t.Context(), telegram.JoinRequest{ChatID: testChannel, FromID: account, InviteLink: link})
	}
	t.Run("confirmed on the request", func(t *testing.T) {
		_, account, link := h.issued(t, true)
		h.fake.Queue(telegramtest.Fault{Method: "approveChatJoinRequest", Lost: true})
		join(account, link)
		if state(account) != "member" || h.fake.Count("banChatMember") != 0 {
			t.Fatalf("state %s after a lost approval, want member without a ban", state(account))
		}
	})
	t.Run("redelivered after the approval took effect", func(t *testing.T) {
		_, account, link := h.issued(t, true)
		h.fake.SetMember(testChannel, account, telegram.StatusMember)
		h.fake.Queue(telegramtest.Fault{Method: "approveChatJoinRequest", Status: 400, Description: "Bad Request: USER_ALREADY_PARTICIPANT"})
		join(account, link)
		if state(account) != "member" || h.fake.Count("banChatMember") != 0 {
			t.Fatalf("state %s, want member without a ban", state(account))
		}
	})
	t.Run("confirmed by the member update", func(t *testing.T) {
		_, account, link := h.issued(t, true)
		h.fake.Queue(telegramtest.Fault{Method: "approveChatJoinRequest", Lost: true})
		h.fake.Queue(telegramtest.Fault{Method: "getChatMember", Status: 502, Description: "Bad Gateway"})
		join(account, link)
		if state(account) != "link_issued" {
			t.Fatalf("state %s after an unsettled approval, want link_issued", state(account))
		}
		h.members.MemberChanged(t.Context(), telegram.MemberChange{ChatID: testChannel, UserID: account,
			Old: telegram.Member{Status: telegram.StatusLeft}, New: telegram.Member{Status: telegram.StatusMember}})
		if state(account) != "member" || h.fake.Count("banChatMember") != 0 {
			t.Fatalf("state %s, want member without a ban", state(account))
		}
	})
	t.Run("confirmed at link expiry", func(t *testing.T) {
		_, account, link := h.issued(t, true)
		h.fake.Queue(telegramtest.Fault{Method: "approveChatJoinRequest", Lost: true})
		h.fake.Queue(telegramtest.Fault{Method: "getChatMember", Status: 502, Description: "Bad Gateway"})
		join(account, link) // and the member update is lost
		h.clock.Advance(linkTTL)
		h.reconcile(t)
		if state(account) != "member" || h.fake.Count("banChatMember") != 0 {
			t.Fatalf("state %s at link expiry, want member without a ban", state(account))
		}
	})
	t.Run("never joined", func(t *testing.T) {
		_, account, _ := h.issued(t, true)
		h.clock.Advance(linkTTL)
		h.reconcile(t)
		if state(account) != "removing" && state(account) != "removed" {
			t.Fatalf("state %s at link expiry, want removal", state(account))
		}
		h.reconcile(t)
		if state(account) != "removed" {
			t.Fatalf("state %s, want removed", state(account))
		}
	})
}

// /start replies take the sender's per-chat limit: a flood of bad tokens
// gets one answer, while a binding's confirmation waits for its chat.
func TestStartRepliesLimited(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	account := newAccount()
	replies := func() int {
		n := 0
		for _, c := range h.fake.Calls() {
			if c.Method == "sendMessage" && c.ChatID == account {
				n++
			}
		}
		return n
	}
	for range 5 {
		h.members.Start(t.Context(), private(account, "arbt_unknown"))
	}
	if replies() != 1 {
		t.Fatalf("%d answers to a /start flood, want 1", replies())
	}
	start := h.clock.Now()
	h.members.Start(t.Context(), private(account, f.bindingToken(t, f.user(t), 10*time.Minute)))
	if replies() != 2 || !strings.HasPrefix(h.lastReply(account), replyLinked) {
		t.Fatal("the binding was not confirmed")
	}
	if waited := h.clock.Now().Sub(start); waited < privateInterval {
		t.Fatalf("the confirmation went out after %s, inside the chat's interval", waited)
	}
}
