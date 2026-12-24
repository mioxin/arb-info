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
	account          int64 // the test account; 0 for none
	apiURL           string

	guided bool // a person takes part (guided.go)
	public bool // the guided part also makes the channel public
	// instructions is the private file with the person's present step.
	instructions string
}

// The chat and the account of a rehearsal; both exist only in the double.
const (
	rehearsalChannel = -1009000000017
	rehearsalAccount = 9_900_017
)

// loadLive reads the live run's settings: nil without QA_TELEGRAM_LIVE, an
// error when it is asked for without the bot or the channel. Errors do not
// repeat the values.
//
// QA_TELEGRAM_LIVE=rehearsal is the guided run on the stand's double. It uses
// the stand's own synthetic token and refuses to start next to the settings
// of a real bot, so no real token can reach another address than Telegram's.
func loadLive() (*liveEnv, error) {
	l := &liveEnv{apiURL: telegram.DefaultAPIURL, tokenFile: os.Getenv("TELEGRAM_TEST_BOT_TOKEN_FILE"),
		public: os.Getenv("QA_TELEGRAM_PUBLIC") == "1"}
	channel, account := os.Getenv("TELEGRAM_TEST_CHANNEL_ID"), os.Getenv("TELEGRAM_TEST_ACCOUNT_ID")
	switch mode := os.Getenv("QA_TELEGRAM_LIVE"); mode {
	case "", "0":
		return nil, nil
	case "1":
	case "guided":
		l.guided = true
	case "rehearsal":
		if l.tokenFile != "" || channel != "" || account != "" {
			return nil, errors.New("QA_TELEGRAM_LIVE=rehearsal refuses TELEGRAM_TEST_ settings: it runs on the double")
		}
		l.guided = true
		l.tokenFile, l.apiURL = os.Getenv("TELEGRAM_BOT_TOKEN_FILE"), os.Getenv("CHANNELS_TELEGRAM_URL")
		channel, account = strconv.Itoa(rehearsalChannel), strconv.Itoa(rehearsalAccount)
	default:
		return nil, errors.New("QA_TELEGRAM_LIVE must be 1, guided or rehearsal")
	}
	if l.tokenFile == "" {
		return nil, errors.New("QA_TELEGRAM_LIVE needs TELEGRAM_TEST_BOT_TOKEN_FILE")
	}
	var err error
	if l.token, err = telegram.ReadToken(l.tokenFile); err != nil {
		return nil, err
	}
	if l.channel, err = strconv.ParseInt(channel, 10, 64); err != nil || l.channel >= 0 {
		return nil, errors.New("QA_TELEGRAM_LIVE needs TELEGRAM_TEST_CHANNEL_ID, a channel's negative chat ID")
	}
	if account != "" {
		if l.account, err = strconv.ParseInt(account, 10, 64); err != nil || l.account <= 0 {
			return nil, errors.New("TELEGRAM_TEST_ACCOUNT_ID is not a user ID")
		}
	}
	if l.guided {
		if l.instructions = os.Getenv("CHANNELS_INSTRUCTIONS"); l.instructions == "" || l.account == 0 {
			return nil, errors.New("the guided run needs TELEGRAM_TEST_ACCOUNT_ID and CHANNELS_INSTRUCTIONS")
		}
	}
	return l, nil
}

// name starts the observations: those of a rehearsal prove nothing about
// Telegram.
func (l *liveEnv) name() string {
	if l.apiURL != telegram.DefaultAPIURL {
		return "rehearsal on the double, external_telegram unverified"
	}
	return "external_telegram"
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
	bot, err := telegram.NewClient(telegram.Config{Token: live.token, APIURL: live.apiURL,
		ErrorsHandler: telegram.NewErrorsHandler(slog.Default())})
	if err != nil {
		return "", err
	}
	if live.guided {
		if err := expectedMembers(ctx, bot, live); err != nil {
			return "", err
		}
	}
	h.notifier.Stop()
	if err := h.forgetSynthetic(ctx); err != nil {
		return "", err
	}
	if err := dropQueued(ctx, live.token, live.apiURL); err != nil {
		return "", err
	}
	// The notifier takes Telegram's own address like no override at all.
	h.notifier, err = h.startNotifierOf(ctx, live.tokenFile, live.apiURL)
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
	observed := fmt.Sprintf("%s: rights and privacy confirmed, D%d sent", live.name(), d.ID)
	if live.guided {
		steps, err := h.guided(ctx, bot, live)
		return observed + "; " + steps, err
	}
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
	b, err := libraryBot(token, apiURL)
	if err == nil {
		var ok bool
		if ok, err = b.DeleteWebhook(ctx, &tgbot.DeleteWebhookParams{DropPendingUpdates: true}); err == nil && ok {
			return nil
		}
	}
	return errors.New("the updates queued for the test bot could not be dropped; the live notifier was not started")
}

// libraryBot is the library's client, for the calls the notifier's own has
// not. Its errors may carry the token: never show them.
func libraryBot(token, apiURL string) (*tgbot.Bot, error) {
	return tgbot.New(token, tgbot.WithSkipGetMe(), tgbot.WithServerURL(apiURL),
		tgbot.WithHTTPClient(telegram.SendTimeout, &http.Client{Timeout: telegram.SendTimeout}),
		tgbot.WithErrorsHandler(telegram.NewErrorsHandler(slog.Default())))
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
	return h.deleteRules(ctx, h.admin)
}

// deleteRules deletes the user's rules; the admin's are the shared ones,
// which alert in the channel.
func (h *harness) deleteRules(ctx context.Context, u user) error {
	var page struct {
		Rules []struct {
			ID string `json:"rule_id"`
		} `json:"rules"`
	}
	if err := h.api(ctx, u, "GET", h.scope(u)+"/rules?limit=100", nil, &page, http.StatusOK); err != nil {
		return err
	}
	for _, r := range page.Rules {
		if err := h.api(ctx, u, "DELETE", h.scope(u)+"/rules/"+r.ID, nil, nil, http.StatusNoContent); err != nil {
			return err
		}
	}
	return nil
}

// removeLive has the notifier remove the test account. The account joined
// by hand and cannot be bound here, so its membership is written directly,
// with the API's login. Without a binding the notifier removes it at once.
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
	_, err = h.app.Exec(ctx, `INSERT INTO arb.channel_memberships (user_id, telegram_user_id) VALUES ($1, $2)`, u.id, live.account)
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
