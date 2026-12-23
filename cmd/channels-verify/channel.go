package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

// The channel scenarios use one private channel. Both start by setting it
// again, which the API refuses while it still has members.
const (
	channelID    = -1009000000002
	otherChannel = -1009000000003
)

var (
	// channelChat reads the channel's messages with sends.
	channelChat = user{chat: channelID}
	allRights   = telegramtest.Rights{Status: "administrator", CanPostMessages: true, CanInviteUsers: true, CanRestrictMembers: true}
)

// --- the channel as the admin and its members see it

// channelPage is what the admin's channel page shows.
type channelPage struct {
	RightsOK        bool       `json:"rights_ok"`
	RightsError     string     `json:"rights_error"`
	RightsCheckedAt *time.Time `json:"rights_checked_at"`
	SenderState     string     `json:"sender_state"`
	SenderError     string     `json:"sender_error"`
}

func (h *harness) channelPage(ctx context.Context) (page channelPage, err error) {
	err = h.api(ctx, h.admin, "GET", "/v1/admin/telegram/channel", nil, &page, http.StatusOK)
	return page, err
}

// setChannel clears the channel and sets it, so that the notifier checks it
// at once and not at the next minute, and waits until the admin sees the
// check's result: the problem, or confirmed rights when problem is empty.
func (h *harness) setChannel(ctx context.Context, id int64, problem string) error {
	for _, v := range []any{nil, id} {
		if err := h.api(ctx, h.admin, "PUT", "/v1/admin/telegram/channel", map[string]any{"channel_chat_id": v}, nil, http.StatusOK); err != nil {
			return err
		}
	}
	return waitUntil(ctx, alertWithin, "the admin sees the channel's check", func() error {
		page, err := h.channelPage(ctx)
		switch {
		case err != nil:
			return err
		case page.RightsCheckedAt == nil:
			return errors.New("not checked yet")
		case page.RightsOK != (problem == "") || !strings.Contains(page.RightsError, problem):
			return fmt.Errorf("rights_ok=%t, error %q; want error %q", page.RightsOK, page.RightsError, problem)
		}
		return nil
	})
}

type membership struct {
	Account   int64  `json:"telegram_user_id"`
	State     string `json:"state"`
	Link      string `json:"invite_link"`
	LastError string `json:"last_error"`
}

const joinPath = "/v1/telegram/channel/join"

// requestJoin asks for a link to the channel and waits for it.
func (h *harness) requestJoin(ctx context.Context, u user) (string, error) {
	if err := h.api(ctx, u, "POST", joinPath, nil, nil, http.StatusCreated); err != nil {
		return "", err
	}
	m, err := h.ownMembership(ctx, u, "link_issued")
	return m.Link, err
}

// ownMembership waits until the user sees their membership in state.
func (h *harness) ownMembership(ctx context.Context, u user, state string) (m membership, err error) {
	err = waitUntil(ctx, alertWithin, "the user's membership is "+state, func() error {
		m = membership{}
		err := h.api(ctx, u, "GET", joinPath, nil, &m, http.StatusOK)
		if err == nil && (m.State != state || m.Account != u.chat) {
			err = fmt.Errorf("it is %s", m.State)
		}
		return err
	})
	return m, err
}

// accountMembership waits until the admin sees the latest membership of a
// Telegram account in state.
func (h *harness) accountMembership(ctx context.Context, account int64, state string, within time.Duration) (m membership, err error) {
	err = waitUntil(ctx, within, "the admin sees the membership "+state, func() error {
		var page struct {
			Members []membership `json:"members"`
		}
		if err := h.api(ctx, h.admin, "GET", "/v1/admin/telegram/members?limit=100", nil, &page, http.StatusOK); err != nil {
			return err
		}
		i := slices.IndexFunc(page.Members, func(m membership) bool { return m.Account == account })
		if i < 0 {
			return errors.New("the account has none")
		}
		if m = page.Members[i]; m.State != state {
			return fmt.Errorf("it is %s", m.State)
		}
		return nil
	})
	return m, err
}

// setGrant gives or removes a grant as the admin does.
func (h *harness) setGrant(ctx context.Context, u user, grant string, on bool) error {
	method := "DELETE"
	if on {
		method = "PUT"
	}
	return h.api(ctx, h.admin, method, "/v1/admin/users/"+u.id+"/grants/"+grant, nil, nil, http.StatusNoContent)
}

// --- the channel as Telegram sees it

// asksToJoin delivers the join request of an account that used a link.
func (h *harness) asksToJoin(ctx context.Context, chat, account int64, link string) error {
	return h.update(ctx, "chat_join_request", map[string]any{
		"chat": map[string]any{"id": chat, "type": "channel", "title": "QA"}, "from": telegramUser(account),
		"user_chat_id": account, "date": time.Now().Unix(),
		"invite_link": map[string]any{"invite_link": link, "creator": map[string]any{"id": telegramtest.BotID, "is_bot": true, "first_name": "QA"},
			"creates_join_request": true, "is_primary": false, "is_revoked": false},
	})
}

// joined delivers the member update of an account that entered the channel.
func (h *harness) joined(ctx context.Context, account int64) error {
	member := func(status string) map[string]any {
		return map[string]any{"status": status, "user": telegramUser(account)}
	}
	return h.update(ctx, "chat_member", map[string]any{
		"chat": map[string]any{"id": channelID, "type": "channel", "title": "QA"}, "from": telegramUser(account),
		"date": time.Now().Unix(), "old_chat_member": member("left"), "new_chat_member": member("member"),
	})
}

// callsOn are the recorded calls of a method about one account in a chat.
func callsOn(calls []telegramtest.Call, method string, chat, account int64) []telegramtest.Call {
	var out []telegramtest.Call
	for _, c := range calls {
		if c.Method == method && c.ChatID == chat && c.UserID == account {
			out = append(out, c)
		}
	}
	return out
}

const (
	getMember = "getChatMember"
	ban       = "banChatMember"
	approve   = "approveChatJoinRequest"
	decline   = "declineChatJoinRequest"
)

// mayNotBan has the double refuse removals from the channel; times as in
// telegramtest.Fault.
func (h *harness) mayNotBan(ctx context.Context, times int) error {
	return h.control(ctx, "fault", telegramtest.Fault{Method: ban, ChatID: channelID, Times: times,
		Status: http.StatusBadRequest, Description: "Bad Request: " + notEnoughRights})
}

const notEnoughRights = "not enough rights to restrict/unrestrict chat member"

// --- 10

func (h *harness) botRights(ctx context.Context) (_ string, err error) {
	restore := func() error {
		return errors.Join(h.control(ctx, "rights", allRights), h.control(ctx, "clear", nil),
			h.control(ctx, "chat", map[string]any{"chat_id": channelID, "username": ""}))
	}
	// The rules made here would alert in the channel during later scenarios.
	defer func() { err = errors.Join(err, restore(), h.deleteRules(ctx, h.admin)) }()

	noPost := allRights
	noPost.CanPostMessages = false
	var refused []int64
	for _, bad := range []struct {
		control string
		body    any
		problem string
	}{
		{"rights", noPost, "administrator rights to post messages"},
		{"chat", map[string]any{"chat_id": channelID, "username": "qa_public"}, "public channel"},
	} {
		if err := h.control(ctx, bad.control, bad.body); err != nil {
			return "", err
		}
		if err := h.setChannel(ctx, channelID, bad.problem); err != nil {
			return "", err
		}
		id, err := h.rule(ctx, h.admin, feeLow, below)
		if err != nil {
			return "", err
		}
		d, err := h.onlyDelivery(ctx, h.admin, id, "revoked", alertWithin)
		if err != nil {
			return "", err
		}
		if sent, err := h.sends(ctx, channelChat); err != nil || len(sent) != 0 {
			return "", errors.Join(err, fmt.Errorf("%d calls to the channel despite %q", len(sent), bad.problem))
		}
		refused = append(refused, d.ID)
		if err := restore(); err != nil {
			return "", err
		}
	}
	if err := h.setChannel(ctx, channelID, ""); err != nil {
		return "", err
	}
	id, err := h.rule(ctx, h.admin, feeLow, below)
	if err != nil {
		return "", err
	}
	sent, err := h.onlyDelivery(ctx, h.admin, id, "sent", alertWithin)
	if err != nil {
		return "", err
	}
	calls, err := h.sends(ctx, channelChat)
	if err != nil {
		return "", err
	}
	if len(calls) != 1 || messages(sendsOf(calls, sent.ID)) != 1 {
		return "", fmt.Errorf("%d calls to the channel, want the one of D%d", len(calls), sent.ID)
	}

	u, err := h.subscriber(ctx, "unremovable", access.GrantChannel)
	if err != nil {
		return "", err
	}
	link, err := h.requestJoin(ctx, u)
	if err != nil {
		return "", err
	}
	if err := h.asksToJoin(ctx, channelID, u.chat, link); err != nil {
		return "", err
	}
	if _, err := h.ownMembership(ctx, u, "member"); err != nil {
		return "", err
	}
	if err := h.mayNotBan(ctx, -1); err != nil {
		return "", err
	}
	if err := h.setGrant(ctx, u, access.GrantChannel, false); err != nil {
		return "", err
	}
	failed, err := h.accountMembership(ctx, u.chat, "revoke_failed", alertWithin)
	if err != nil {
		return "", err
	}
	if !strings.Contains(failed.LastError, notEnoughRights) {
		return "", fmt.Errorf("the admin sees %q as the reason of the failed removal", failed.LastError)
	}
	restored := time.Now()
	if err := h.control(ctx, "clear", nil); err != nil {
		return "", err
	}
	// The first retry comes 5 s after the failure, a second one 10 s later.
	if _, err := h.accountMembership(ctx, u.chat, "removed", 2*alertWithin); err != nil {
		return "", err
	}
	took := time.Since(restored)
	if calls, err = h.calls(ctx); err != nil {
		return "", err
	}
	bans, checks := callsOn(calls, ban, channelID, u.chat), callsOn(calls, getMember, channelID, u.chat)
	if len(bans) < 2 || len(checks) == 0 || !checks[len(checks)-1].At.After(bans[len(bans)-1].At) {
		return "", fmt.Errorf("%d bans and %d member checks, want a refused ban, a repeated one and a check after it", len(bans), len(checks))
	}
	return fmt.Sprintf("D%d and D%d revoked without a call, D%d sent once the channel was private with every right; removal: revoke_failed (%s), removed %s after the right returned, on ban %d, then confirmed",
		refused[0], refused[1], sent.ID, failed.LastError, took.Round(time.Millisecond), len(bans)), nil
}

// --- 11

// removedWithin is the contract's bound for a removed channel grant.
const removedWithin = 10 * time.Second

func (h *harness) channelAccess(ctx context.Context) (string, error) {
	if err := h.setChannel(ctx, channelID, ""); err != nil {
		return "", err
	}
	u, err := h.subscriber(ctx, "channel")
	if err != nil {
		return "", err
	}
	if err := h.api(ctx, u, "POST", joinPath, nil, nil, http.StatusForbidden); err != nil {
		return "", fmt.Errorf("without the grant: %w", err)
	}
	if err := h.setGrant(ctx, u, access.GrantChannel, true); err != nil {
		return "", err
	}
	firstLink, err := h.requestJoin(ctx, u)
	if err != nil {
		return "", err
	}
	// The notifier handles updates one at a time and in order: once the last
	// request has made the user a member, the first two are decided.
	stranger := h.newAccount()
	err = errors.Join(
		h.asksToJoin(ctx, channelID, stranger, firstLink),
		h.asksToJoin(ctx, otherChannel, u.chat, firstLink),
		h.asksToJoin(ctx, channelID, u.chat, firstLink))
	if err != nil {
		return "", err
	}
	if _, err := h.ownMembership(ctx, u, "member"); err != nil {
		return "", err
	}
	calls, err := h.calls(ctx)
	if err != nil {
		return "", err
	}
	declined, approved := len(callsOn(calls, decline, channelID, stranger)), len(callsOn(calls, approve, channelID, u.chat))
	wrong := len(callsOn(calls, approve, channelID, stranger)) + len(callsOn(calls, approve, otherChannel, u.chat))
	if declined != 1 || approved != 1 || wrong != 0 {
		return "", fmt.Errorf("the other account was declined %d times, the bound one approved %d times, %d wrong approvals", declined, approved, wrong)
	}

	if err := h.untrackedJoin(ctx, u); err != nil {
		return "", err
	}
	first := u.chat
	if u, err = h.replaceAccount(ctx, u, firstLink); err != nil {
		return "", err
	}
	link, err := h.requestJoin(ctx, u)
	if err != nil {
		return "", err
	}
	if err := h.asksToJoin(ctx, channelID, u.chat, link); err != nil {
		return "", err
	}
	if _, err := h.ownMembership(ctx, u, "member"); err != nil {
		return "", err
	}
	if err := h.blockBot(ctx, u); err != nil {
		return "", err
	}

	if err := h.setGrant(ctx, u, access.GrantChannel, false); err != nil {
		return "", err
	}
	removing := time.Now()
	if _, err := h.accountMembership(ctx, u.chat, "removed", removedWithin); err != nil {
		return "", err
	}
	took := time.Since(removing)
	if calls, err = h.calls(ctx); err != nil {
		return "", err
	}
	revoked := slices.ContainsFunc(calls, func(c telegramtest.Call) bool {
		return c.Method == "revokeChatInviteLink" && c.ChatID == channelID && c.InviteLink == link
	})
	if bans := len(callsOn(calls, ban, channelID, u.chat)); bans != 1 || !revoked {
		return "", fmt.Errorf("the account was banned %d times, its link revoked: %t", bans, revoked)
	}
	return fmt.Sprintf("the bound account joined, another account was declined, the request for another chat was not approved; an untracked account was removed and audited; account %d was out before %d could join; the membership outlived the blocked bot; removed %s after the grant, with its link revoked",
		first, u.chat, took.Round(time.Millisecond)), nil
}

// untrackedJoin has the member and then a stranger enter the channel, as
// Telegram reports it: only the stranger is removed, and that is audited.
func (h *harness) untrackedJoin(ctx context.Context, member user) error {
	stranger := h.newAccount()
	err := errors.Join(
		h.joined(ctx, member.chat),
		h.control(ctx, "member", map[string]any{"chat_id": channelID, "user_id": stranger, "status": "member"}),
		h.joined(ctx, stranger))
	if err != nil {
		return err
	}
	err = waitUntil(ctx, alertWithin, "the untracked removal is audited", func() error {
		n, err := h.untrackedRemovals(ctx, stranger)
		if err == nil && n != 1 {
			err = fmt.Errorf("%d audit rows", n)
		}
		return err
	})
	if err != nil {
		return err
	}
	calls, err := h.calls(ctx)
	if err != nil {
		return err
	}
	removed, kept := len(callsOn(calls, ban, channelID, stranger)), len(callsOn(calls, ban, channelID, member.chat))
	if removed != 1 || kept != 0 {
		return fmt.Errorf("the untracked account was banned %d times, the member %d times", removed, kept)
	}
	return nil
}

// untrackedRemovals counts the audited removals of the account as an untracked
// one.
func (h *harness) untrackedRemovals(ctx context.Context, account int64) (int, error) {
	var n int
	err := h.app.QueryRow(ctx, `SELECT count(*) FROM arb.access_audit WHERE action = 'channel.member.untracked_removed' AND target = $1`,
		strconv.FormatInt(account, 10)).Scan(&n)
	return n, err
}

// replaceAccount binds a second account to a member. The first removal is
// refused, so for the 5 s until its repetition the first account is still
// in the channel: the second gets no link and cannot use the first's. It
// returns once the first account is out.
func (h *harness) replaceAccount(ctx context.Context, u user, link string) (user, error) {
	if err := h.mayNotBan(ctx, 1); err != nil {
		return u, err
	}
	first := u.chat
	u, err := h.link(ctx, u)
	if err != nil {
		return u, err
	}
	if _, err := h.accountMembership(ctx, first, "revoke_failed", alertWithin); err != nil {
		return u, err
	}
	if err := h.api(ctx, u, "POST", joinPath, nil, nil, http.StatusConflict); err != nil {
		return u, fmt.Errorf("while the first account is in the channel: %w", err)
	}
	if err := h.asksToJoin(ctx, channelID, u.chat, link); err != nil {
		return u, err
	}
	if _, err := h.accountMembership(ctx, first, "removed", 2*alertWithin); err != nil {
		return u, err
	}
	calls, err := h.calls(ctx)
	if err != nil {
		return u, err
	}
	bans := callsOn(calls, ban, channelID, first)
	declined := callsOn(calls, decline, channelID, u.chat)
	if len(bans) != 2 || len(declined) != 1 || !declined[0].At.Before(bans[1].At) || len(callsOn(calls, approve, channelID, u.chat)) != 0 {
		return u, fmt.Errorf("%d bans of the first account, %d declined requests of the second, want its request declined between two bans", len(bans), len(declined))
	}
	return u, nil
}

// blockBot has the user block the bot: an alert fails, the binding becomes
// blocked, and the membership stays through later reconciliations, which
// run every second. The caller's count of bans covers the rest of the time.
func (h *harness) blockBot(ctx context.Context, u user) error {
	err := h.control(ctx, "fault", telegramtest.Fault{Method: "sendMessage", ChatID: u.chat,
		Status: http.StatusForbidden, Description: "Forbidden: bot was blocked by the user"})
	if err != nil {
		return err
	}
	id, err := h.rule(ctx, u, feeLow, below)
	if err != nil {
		return err
	}
	if _, err := h.onlyDelivery(ctx, u, id, "failed", alertWithin); err != nil {
		return err
	}
	if err := h.bindingIs(ctx, u, "blocked"); err != nil {
		return err
	}
	if err := sleepUntil(ctx, time.Now().Add(3*time.Second)); err != nil {
		return err
	}
	var m membership
	if err := h.api(ctx, u, "GET", joinPath, nil, &m, http.StatusOK); err != nil {
		return err
	}
	if m.State != "member" {
		return fmt.Errorf("the membership is %s after the user blocked the bot", m.State)
	}
	return nil
}
