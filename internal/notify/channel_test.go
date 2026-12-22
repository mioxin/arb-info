package notify

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

func (h *tg) membershipState(t *testing.T, account int64) string {
	t.Helper()
	return h.value(t, `SELECT state FROM arb.channel_memberships WHERE telegram_user_id = $1
		ORDER BY membership_id DESC LIMIT 1`, account)
}

// reconcileFor reconciles once a second on the fake clock until the
// membership reaches want, and returns how long that took.
func (h *tg) reconcileFor(t *testing.T, account int64, want string, within time.Duration) time.Duration {
	t.Helper()
	start := h.clock.Now()
	for h.clock.Now().Sub(start) <= within {
		h.reconcile(t)
		if h.membershipState(t, account) == want {
			return h.clock.Now().Sub(start)
		}
		h.clock.Advance(reconcileEvery)
	}
	t.Fatalf("membership %s after %s, want %s", h.membershipState(t, account), within, want)
	return 0
}

// A removed channel grant removes the member within 10 s, with the link
// revoked and Telegram's confirmation.
func TestReconcileGrantRemoval(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	since := time.Now()
	user, account, _ := h.joined(t)
	f.execApp(t, `DELETE FROM arb.grants WHERE user_id = $1 AND scope = 'channel'`, user)
	took := h.reconcileFor(t, account, "removed", 10*time.Second)
	t.Logf("removed after %s", took)
	if h.fake.Member(testChannel, account) != "left" || h.fake.Count("revokeChatInviteLink") != 1 ||
		h.audits(t, "channel.member.remove", since) != 1 {
		t.Fatal("member not removed from Telegram, link not revoked, or not audited")
	}
}

// A ban refused for missing rights is revoke_failed, visible with its
// reason, and completed once the rights return.
func TestReconcileMissingRights(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	user, account, _ := h.joined(t)
	h.fake.Queue(telegramtest.Fault{Method: "banChatMember", Status: 400,
		Description: "Bad Request: not enough rights to restrict/unrestrict chat member", Times: -1})
	f.execApp(t, `DELETE FROM arb.grants WHERE user_id = $1 AND scope = 'channel'`, user)
	h.reconcile(t)
	if h.membershipState(t, account) != "revoke_failed" ||
		!strings.Contains(h.value(t, `SELECT last_error FROM arb.channel_memberships WHERE telegram_user_id = $1`, account), "not enough rights") {
		t.Fatal("failed removal not visible")
	}
	h.fake.Clear()
	h.clock.Advance(retryFailedAfter - time.Second)
	h.reconcile(t)
	if h.membershipState(t, account) != "revoke_failed" {
		t.Fatal("retried before the backoff")
	}
	h.reconcileFor(t, account, "removed", 2*time.Second)
	if h.fake.Member(testChannel, account) != "left" {
		t.Fatal("account still in the channel")
	}
}

// A user who blocked the bot keeps the membership: the identity is still
// proven.
func TestReconcileKeepsBlockedBinding(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	user, account, _ := h.joined(t)
	f.exec(t, `UPDATE arb.telegram_bindings SET state = 'blocked' WHERE user_id = $1`, user)
	for range 3 {
		h.reconcile(t)
		h.clock.Advance(reconcileEvery)
	}
	if h.membershipState(t, account) != "member" || h.fake.Count("banChatMember") != 0 {
		t.Fatal("a blocked binding removed the member")
	}
}

// The rights check requires a private channel in which the bot is an
// administrator that can post, invite and restrict.
func TestRightsCheck(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	f.channel(t)
	check := func(wantOK bool, wantReason string) {
		t.Helper()
		if err := h.members.checkRights(t.Context(), mustProbe(t, h)); err != nil {
			t.Fatal(err)
		}
		got := h.value(t, `SELECT rights_ok::text || '|' || coalesce(rights_error, '') FROM arb.telegram_settings`)
		if want := map[bool]string{true: "true", false: "false"}[wantOK] + "|" + wantReason; got != want {
			t.Fatalf("rights %q, want %q", got, want)
		}
	}
	check(true, "")
	h.fake.SetUsername(testChannel, "public_qa")
	check(false, reasonPublic)
	h.fake.SetUsername(testChannel, "")
	h.fake.SetRights(telegramtest.Rights{Status: "administrator", CanPostMessages: true, CanInviteUsers: true})
	check(false, reasonRights)
}

// Rights checked before the channel last changed open nothing: no link is
// issued, no join approved and no failed removal retried until the next
// check.
func TestMembershipWaitsForRightsOfNewChannel(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	f.channel(t)
	requester := f.user(t)
	f.grant(t, requester, "channel")
	requested := f.account(t, requester)
	f.execApp(t, `INSERT INTO arb.channel_memberships (user_id, telegram_user_id) VALUES ($1, $2)`, requester, requested)
	_, issued, link := h.issued(t, true)
	leaver, failed, _ := h.issued(t, false)
	f.exec(t, `UPDATE arb.channel_memberships SET state = 'revoke_failed', updated_at = now() - interval '1 minute' WHERE user_id = $1`, leaver)
	f.execApp(t, `UPDATE arb.telegram_settings SET updated_at = clock_timestamp()`)

	h.reconcile(t)
	h.members.JoinRequest(t.Context(), telegram.JoinRequest{ChatID: testChannel, FromID: issued, InviteLink: link})
	for account, want := range map[int64]string{requested: "link_requested", issued: "link_issued", failed: "revoke_failed"} {
		if got := h.membershipState(t, account); got != want {
			t.Errorf("before the check: %s, want %s", got, want)
		}
	}
	if h.fake.Member(testChannel, issued) != "left" || h.fake.Count("banChatMember") != 0 {
		t.Error("Telegram membership changed before the check")
	}

	if err := h.members.checkRights(t.Context(), mustProbe(t, h)); err != nil {
		t.Fatal(err)
	}
	h.reconcile(t)
	h.members.JoinRequest(t.Context(), telegram.JoinRequest{ChatID: testChannel, FromID: issued, InviteLink: link})
	for account, want := range map[int64]string{requested: "link_issued", issued: "member", failed: "removed"} {
		if got := h.membershipState(t, account); got != want {
			t.Errorf("after the check: %s, want %s", got, want)
		}
	}
}

func mustProbe(t *testing.T, h *tg) telegram.Me {
	t.Helper()
	me, err := h.send.probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return me
}

// Failed removals back off exponentially and wait while the bot lacks its
// rights, so a bulk revocation without rights does not spend the bot's
// budget on calls that cannot succeed.
func TestReconcileFailedRemovalBackoff(t *testing.T) {
	f := newFixture(t)
	h := newTG(t, f)
	user, account, _ := h.joined(t)
	h.fake.Queue(telegramtest.Fault{Method: "banChatMember", Status: 400,
		Description: "Bad Request: not enough rights to restrict/unrestrict chat member", Times: -1})
	f.execApp(t, `DELETE FROM arb.grants WHERE user_id = $1 AND scope = 'channel'`, user)
	start := h.clock.Now()
	var attempts []time.Duration
	tick := func(seconds int) {
		for range seconds {
			before := h.fake.Count("banChatMember")
			h.reconcile(t)
			if h.fake.Count("banChatMember") > before {
				attempts = append(attempts, h.clock.Now().Sub(start).Truncate(time.Second))
			}
			h.clock.Advance(reconcileEvery)
		}
	}
	tick(40)
	want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 35 * time.Second}
	if fmt.Sprint(attempts) != fmt.Sprint(want) {
		t.Fatalf("removal attempts at %v, want %v", attempts, want)
	}
	f.exec(t, `UPDATE arb.telegram_settings SET rights_ok = false`)
	attempts = nil
	tick(120)
	if len(attempts) != 0 {
		t.Fatalf("retried without rights at %v", attempts)
	}
	h.fake.Clear()
	f.exec(t, `UPDATE arb.telegram_settings SET rights_ok = true`)
	h.reconcileFor(t, account, "removed", 2*time.Second)
}
