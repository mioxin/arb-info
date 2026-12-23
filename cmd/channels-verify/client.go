package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
	"github.com/mioxin/arb-info/internal/qaproc"
)

const (
	eth     = "synthetic:ETH"
	feeLow  = "fee-low"
	feeHigh = "fee-high"
	size    = "100"
	// alertWithin bounds an undisturbed alert: the rule cache reloads every
	// 2 s and a chat takes one message per second.
	alertWithin = 15 * time.Second
)

var httpClient = http.Client{Timeout: 10 * time.Second}

// request sends body as JSON and decodes a JSON answer into out, if any.
// Errors name the path only: a URL or a body may hold a secret.
func request(ctx context.Context, method, base, path, session string, body, out any, want int) error {
	var content io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, content)
	if err != nil {
		return err
	}
	if session != "" {
		req.AddCookie(&http.Cookie{Name: access.SecureCookie, Value: session})
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: no answer", method, path)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s: status %d, want %d", method, path, resp.StatusCode, want)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: unreadable answer", method, path)
	}
	return nil
}

func (h *harness) api(ctx context.Context, u user, method, path string, body, out any, want int) error {
	return request(ctx, method, h.env.apiURL, path, u.session, body, out, want)
}

// --- accounts

type user struct {
	id, session string
	chat        int64
}

// secret adds a value to the leak scan of run.sh.
func (h *harness) secret(kind, value string) error {
	f, err := os.OpenFile(h.env.secretsFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s %s\n", kind, value)
	return errors.Join(err, f.Close())
}

// member registers an account from an invitation and signs it in.
func (h *harness) member(ctx context.Context, name, role string, grants ...string) (user, error) {
	inv, err := h.access.CreateInvitation(ctx, pgtype.UUID{}, role, grants, time.Hour)
	if err != nil {
		return user{}, err
	}
	password := rand.Text()
	if err := errors.Join(h.secret("invitation", inv.Token), h.secret("password", password)); err != nil {
		return user{}, err
	}
	id, err := h.access.Register(ctx, inv.Token, "verify-"+name, password)
	if err != nil {
		return user{}, err
	}
	session, err := h.access.Login(ctx, "verify-"+name, password)
	if err != nil {
		return user{}, err
	}
	return user{id: id.String(), session: session.Token}, h.secret("session", session.Token)
}

// subscriber is a member with the bot grant and a linked Telegram account.
func (h *harness) subscriber(ctx context.Context, name string, grants ...string) (user, error) {
	u, err := h.member(ctx, name, access.RoleMember, append(grants, access.GrantBot)...)
	if err != nil {
		return u, err
	}
	return h.link(ctx, u)
}

func (h *harness) newAccount() int64 {
	h.lastAccount++
	return h.lastAccount
}

// update has the double deliver one update to the notifier.
func (h *harness) update(ctx context.Context, kind string, content map[string]any) error {
	h.lastUpdate++
	return h.control(ctx, "update", map[string]any{"update_id": h.lastUpdate, kind: content})
}

// link binds a new Telegram account to the user, in place of an earlier one,
// and waits for its confirmation message.
func (h *harness) link(ctx context.Context, u user) (user, error) {
	u.chat = h.newAccount()
	token, err := h.bindingToken(ctx, u)
	if err != nil {
		return u, err
	}
	err = h.update(ctx, "message", map[string]any{
		"message_id": 1, "date": time.Now().Unix(), "text": "/start " + token,
		"chat": map[string]any{"id": u.chat, "type": "private"}, "from": telegramUser(u.chat),
	})
	if err != nil {
		return u, err
	}
	return u, waitUntil(ctx, alertWithin, "the account is linked", func() error {
		sent, err := h.sends(ctx, u)
		if err == nil && (len(sent) != 1 || !strings.Contains(sent[0].Text, "Linked to")) {
			err = errors.New("no confirmation message")
		}
		return err
	})
}

// bindingToken issues a binding link and returns its one-time token.
func (h *harness) bindingToken(ctx context.Context, u user) (string, error) {
	var issued struct {
		Link string `json:"link"`
	}
	if err := h.api(ctx, u, "POST", "/v1/telegram/binding", nil, &issued, http.StatusCreated); err != nil {
		return "", err
	}
	link, err := url.Parse(issued.Link)
	if err != nil || link.Query().Get("start") == "" {
		return "", errors.New("the binding link has no token")
	}
	token := link.Query().Get("start")
	return token, h.secret("binding-token", token)
}

// binding is the user's Telegram binding, as the web shows it.
type binding struct {
	State   string `json:"state"` // none, active or blocked
	Account int64  `json:"telegram_user_id"`
}

func (h *harness) binding(ctx context.Context, u user) (b binding, err error) {
	err = h.api(ctx, u, "GET", "/v1/telegram/binding", nil, &b, http.StatusOK)
	return b, err
}

func (h *harness) bindingIs(ctx context.Context, u user, state string) error {
	b, err := h.binding(ctx, u)
	if err == nil && b.State != state {
		err = fmt.Errorf("the binding is %s, want %s", b.State, state)
	}
	return err
}

func telegramUser(id int64) map[string]any {
	return map[string]any{"id": id, "is_bot": false, "first_name": "QA"}
}

// --- rules and deliveries

// scope is the path prefix of a user's own rules and deliveries. The admin
// has the shared rules, which alert in the channel, and every delivery.
func (h *harness) scope(u user) string {
	if u.id == h.admin.id {
		return "/v1/admin"
	}
	return "/v1"
}

// rule watches the synthetic ETH route in one view; its size is 100 USDT.
// It returns the rule's ID.
func (h *harness) rule(ctx context.Context, u user, preset, threshold string) (string, error) {
	var created struct {
		ID string `json:"rule_id"`
	}
	err := h.api(ctx, u, "POST", h.scope(u)+"/rules", map[string]any{
		"preset_version": preset, "requested_quote": size, "assets": []string{eth},
		"metric": "net_profit_quote", "threshold": threshold,
	}, &created, http.StatusCreated)
	return created.ID, err
}

type delivery struct {
	ID        int64  `json:"delivery_id"`
	RuleID    string `json:"rule_id"`
	State     string `json:"state"`
	Attempts  int    `json:"attempts"`
	ExpiresAt int64  `json:"expires_at_ms"`
	Payload   struct {
		EpisodeID string `json:"episode_id"`
		Revision  int64  `json:"revision"`
	} `json:"payload"`
}

// deliveries is the user's delivery log, newest first, as the web shows it.
func (h *harness) deliveries(ctx context.Context, u user) ([]delivery, error) {
	var page struct {
		Deliveries []delivery `json:"deliveries"`
	}
	err := h.api(ctx, u, "GET", h.scope(u)+"/deliveries?limit=100", nil, &page, http.StatusOK)
	return page.Deliveries, err
}

// onlyDelivery waits until the rule has exactly one delivery, in state.
func (h *harness) onlyDelivery(ctx context.Context, u user, ruleID, state string, within time.Duration) (delivery, error) {
	var found delivery
	err := waitUntil(ctx, within, "the alert is "+state, func() error {
		all, err := h.deliveries(ctx, u)
		if err != nil {
			return err
		}
		of := ofRule(all, ruleID)
		if len(of) != 1 {
			return fmt.Errorf("%d deliveries", len(of))
		}
		if found = of[0]; found.State != state {
			return fmt.Errorf("state %s after %d attempts", found.State, found.Attempts)
		}
		return nil
	})
	return found, err
}

func ofRule(all []delivery, ruleID string) []delivery {
	var out []delivery
	for _, d := range all {
		if d.RuleID == ruleID {
			out = append(out, d)
		}
	}
	return out
}

// signal is the ETH route's current signal of a view, from GET /v1/signals.
func (h *harness) signal(ctx context.Context, u user, preset string) (engine.Signal, error) {
	var snapshot struct {
		Signals []engine.Signal `json:"signals"`
	}
	err := h.api(ctx, u, "GET", "/v1/signals?preset_version="+preset+"&requested_quote="+size, nil, &snapshot, http.StatusOK)
	if err != nil {
		return engine.Signal{}, err
	}
	for _, s := range snapshot.Signals {
		if s.Buy.BaseAssetID == eth {
			return s, nil
		}
	}
	return engine.Signal{}, errors.New("no ETH signal")
}

// --- the Telegram double

func (h *harness) control(ctx context.Context, name string, body any) error {
	return request(ctx, "POST", h.env.telegramURL, "/control/"+name, "", body, nil, http.StatusNoContent)
}

func (h *harness) calls(ctx context.Context) ([]telegramtest.Call, error) {
	var calls []telegramtest.Call
	err := request(ctx, "GET", h.env.telegramURL, "/control/calls", "", nil, &calls, http.StatusOK)
	return calls, err
}

// sends are the sendMessage calls to the user's chat, refused ones included.
func (h *harness) sends(ctx context.Context, u user) ([]telegramtest.Call, error) {
	calls, err := h.calls(ctx)
	var out []telegramtest.Call
	for _, c := range calls {
		if c.Method == "sendMessage" && c.ChatID == u.chat {
			out = append(out, c)
		}
	}
	return out, err
}

// refused answers the chat's next sends with 429.
func (h *harness) refused(ctx context.Context, u user, retryAfter, times int) error {
	return h.control(ctx, "fault", telegramtest.Fault{Method: "sendMessage", ChatID: u.chat,
		Status: http.StatusTooManyRequests, Description: "Too Many Requests", RetryAfter: retryAfter, Times: times})
}

// reference is the last line of every alert.
func reference(id int64) string { return fmt.Sprintf("\nref D%d", id) }

// sendsOf are the calls that carried the delivery.
func sendsOf(calls []telegramtest.Call, id int64) []telegramtest.Call {
	var out []telegramtest.Call
	for _, c := range calls {
		if c.Method == "sendMessage" && strings.HasSuffix(c.Text, reference(id)) {
			out = append(out, c)
		}
	}
	return out
}

// messages counts the calls that created a message.
func messages(calls []telegramtest.Call) int {
	n := 0
	for _, c := range calls {
		if c.MessageID != 0 {
			n++
		}
	}
	return n
}

// --- the notifier

type notifierStatus struct {
	Role           string `json:"role"` // leader or standby
	Terms          int64  `json:"leader_terms"`
	ConsumerSeq    *int64 `json:"consumer_seq"` // stored, so the same on every process
	Committed      int64  `json:"messages_committed"`
	ReplayGuarded  int64  `json:"replay_guarded"`
	ExpiredSkipped int64  `json:"expired_skipped"`
	Inserted       int64  `json:"deliveries_inserted"`
	Refreshes      int64  `json:"refresh_requests"`
}

func status(ctx context.Context, notifier *qaproc.Process) (notifierStatus, error) {
	var s notifierStatus
	if notifier == nil { // an earlier scenario could not start it again
		return s, errors.New("the notifier is not running")
	}
	err := request(ctx, "GET", notifier.Base, "/status", "", nil, &s, http.StatusOK)
	return s, err
}
