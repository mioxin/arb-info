package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	tgbot "github.com/go-telegram/bot"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/telegram"
)

// liveNumber is the scenario of the run against Telegram.
const liveNumber = "17"

// liveEnv is a test bot in a private test channel of the real Telegram.
type liveEnv struct {
	tokenFile, token string
	channel          int64
	account          int64 // a joined test account to remove; 0 for none
}

// loadLive reads the live run's settings: nil unless QA_TELEGRAM_LIVE=1, an
// error when it is asked for without the bot or the channel. Errors do not
// repeat the values.
func loadLive() (*liveEnv, error) {
	if os.Getenv("QA_TELEGRAM_LIVE") != "1" {
		return nil, nil
	}
	l := &liveEnv{tokenFile: os.Getenv("TELEGRAM_TEST_BOT_TOKEN_FILE")}
	if l.tokenFile == "" {
		return nil, errors.New("QA_TELEGRAM_LIVE=1 needs TELEGRAM_TEST_BOT_TOKEN_FILE")
	}
	var err error
	if l.token, err = telegram.ReadToken(l.tokenFile); err != nil {
		return nil, err
	}
	if l.channel, err = strconv.ParseInt(os.Getenv("TELEGRAM_TEST_CHANNEL_ID"), 10, 64); err != nil || l.channel >= 0 {
		return nil, errors.New("QA_TELEGRAM_LIVE=1 needs TELEGRAM_TEST_CHANNEL_ID, a channel's negative chat ID")
	}
	if raw := os.Getenv("TELEGRAM_TEST_ACCOUNT_ID"); raw != "" {
		if l.account, err = strconv.ParseInt(raw, 10, 64); err != nil || l.account <= 0 {
			return nil, errors.New("TELEGRAM_TEST_ACCOUNT_ID is not a user ID")
		}
	}
	return l, nil
}

// live repeats the channel's main path against Telegram itself, with a
// notifier that has the test bot's token. Observations name neither the
// channel nor the account; the database log of the evidence holds both.
func (h *harness) live(ctx context.Context) (string, error) {
	live := h.env.live
	if live == nil {
		return "external_telegram: unverified (needs QA_TELEGRAM_LIVE=1 and a test bot)", errSkipped
	}
	_, secret, _ := strings.Cut(live.token, ":")
	if err := errors.Join(h.secret("live-bot-token", live.token), h.secret("live-bot-token-secret", secret)); err != nil {
		return "", err
	}
	bot, err := telegram.NewClient(telegram.Config{Token: live.token, APIURL: telegram.DefaultAPIURL,
		ErrorsHandler: telegram.NewErrorsHandler(slog.Default())})
	if err != nil {
		return "", err
	}
	h.notifier.Stop()
	if err := h.forgetSynthetic(ctx); err != nil {
		return "", err
	}
	if err := dropQueued(ctx, live.token, telegram.DefaultAPIURL); err != nil {
		return "", err
	}
	h.notifier, err = h.spawn(ctx, "notifier", "POSTGRES_DSN="+h.env.notifierDSN,
		"TELEGRAM_BOT_TOKEN_FILE="+live.tokenFile, "WEB_BASE_URL="+h.env.webURL)
	if err != nil {
		return "", err
	}
	// The check refuses a public channel and a bot without its rights.
	if err := h.setChannel(ctx, live.channel, ""); err != nil {
		return "", err
	}
	id, err := h.rule(ctx, h.admin, feeLow, below)
	if err != nil {
		return "", err
	}
	d, err := h.onlyDelivery(ctx, h.admin, id, "sent", 2*alertWithin)
	if err != nil {
		return "", err
	}
	observed := fmt.Sprintf("external_telegram: rights and privacy confirmed, D%d sent", d.ID)
	if live.account == 0 {
		return observed + "; removal unverified (no TELEGRAM_TEST_ACCOUNT_ID)", nil
	}
	if err := h.removeLive(ctx, bot, live); err != nil {
		return observed, err
	}
	return observed + "; the test account was removed", nil
}

// dropQueued discards the updates Telegram has kept for the bot since its
// last poll. The live notifier would act on them: whoever joined the channel
// before the run has no membership here and would be removed. Updates that
// arrive after this call are still handled. The error is a fixed text,
// because the library's may carry the token.
func dropQueued(ctx context.Context, token, apiURL string) error {
	failed := errors.New("the updates queued for the test bot could not be dropped; the live notifier was not started")
	b, err := tgbot.New(token, tgbot.WithSkipGetMe(), tgbot.WithServerURL(apiURL),
		tgbot.WithHTTPClient(telegram.SendTimeout, &http.Client{Timeout: telegram.SendTimeout}),
		tgbot.WithErrorsHandler(telegram.NewErrorsHandler(slog.Default())))
	if err != nil {
		return failed
	}
	if ok, err := b.DeleteWebhook(ctx, &tgbot.DeleteWebhookParams{DropPendingUpdates: true}); err != nil || !ok {
		return failed
	}
	return nil
}

// forgetSynthetic leaves nothing by which the live notifier could address
// the synthetic accounts: their IDs may belong to real people.
func (h *harness) forgetSynthetic(ctx context.Context) error {
	if _, err := h.db.Exec(ctx, `UPDATE arb.telegram_bindings SET state = 'revoked', updated_at = now() WHERE state <> 'revoked'`); err != nil {
		return err
	}
	// Clearing a set channel is refused while it has members, and without a
	// channel nobody can become one, so no membership is left either way.
	if err := h.api(ctx, h.admin, "PUT", "/v1/admin/telegram/channel", map[string]any{"channel_chat_id": nil}, nil, http.StatusOK); err != nil {
		return err
	}
	// A rule left by a failed scenario would alert in the test channel.
	return h.deleteSharedRules(ctx)
}

// deleteSharedRules deletes every rule that alerts in the channel.
func (h *harness) deleteSharedRules(ctx context.Context) error {
	var page struct {
		Rules []struct {
			ID string `json:"rule_id"`
		} `json:"rules"`
	}
	if err := h.api(ctx, h.admin, "GET", "/v1/admin/rules?limit=100", nil, &page, http.StatusOK); err != nil {
		return err
	}
	for _, r := range page.Rules {
		if err := h.api(ctx, h.admin, "DELETE", "/v1/admin/rules/"+r.ID, nil, nil, http.StatusNoContent); err != nil {
			return err
		}
	}
	return nil
}

// removeLive has the notifier remove the test account. The account joined
// by hand and cannot be bound here, so its membership is written directly,
// already due for removal.
func (h *harness) removeLive(ctx context.Context, bot *telegram.Client, live *liveEnv) error {
	before, err := bot.GetChatMember(ctx, live.channel, live.account)
	if err != nil {
		return err
	}
	if before.Status != telegram.StatusMember {
		return fmt.Errorf("the test account is %s in the channel, want a member", before.Status)
	}
	u, err := h.member(ctx, "live", access.RoleMember)
	if err != nil {
		return err
	}
	_, err = h.db.Exec(ctx, `INSERT INTO arb.channel_memberships (user_id, telegram_user_id, state) VALUES ($1, $2, 'removing')`, u.id, live.account)
	if err != nil {
		return err
	}
	if _, err := h.accountMembership(ctx, live.account, "removed", time.Minute); err != nil {
		return err
	}
	after, err := bot.GetChatMember(ctx, live.channel, live.account)
	if err == nil && after.InChat() {
		err = errors.New("the test account is still in the channel")
	}
	return err
}
