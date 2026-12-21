package notify

import (
	"context"
	"errors"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegram"
)

// errNotReady stops a membership step when the term is stale or the
// sender halted; the step is left as it was and retried later.
var errNotReady = errors.New("notify: the leader may not call Telegram now")

// pacedBot is the Bot API client of the membership side: every call waits
// for a proven term and a running sender, then for a token of the sender's
// global limiter (and any global 429 pause), so update handling and the
// reconciler share the bot's budget with alert sends; a 429 answer pauses
// the chat it was about. Per-chat limits are the caller's (reply).
type pacedBot struct {
	bot    telegram.Bot
	limits *limits
	clock  clock
	ready  func() bool
}

var _ telegram.Bot = (*pacedBot)(nil)

func (p *pacedBot) wait(ctx context.Context) error {
	if !p.ready() {
		return errNotReady
	}
	if err := p.clock.Sleep(ctx, p.limits.globalPauseLeft(p.clock.Now())); err != nil {
		return err
	}
	if err := p.clock.Sleep(ctx, p.limits.reserveGlobal(p.clock.Now())); err != nil {
		return err
	}
	if !p.ready() {
		return errNotReady
	}
	return nil
}

// observe feeds a 429 answer to the limits, as the sender does.
func (p *pacedBot) observe(chat int64, err error) error {
	if e := telegram.AsError(err); err != nil && e.Kind == telegram.RetryAfter {
		p.limits.pause(chat, e.RetryAfter, p.clock.Now())
	}
	return err
}

func (p *pacedBot) SendMessage(ctx context.Context, chat int64, text string) (int64, error) {
	if err := p.wait(ctx); err != nil {
		return 0, err
	}
	id, err := p.bot.SendMessage(ctx, chat, text)
	return id, p.observe(chat, err)
}

func (p *pacedBot) GetMe(ctx context.Context) (telegram.Me, error) {
	if err := p.wait(ctx); err != nil {
		return telegram.Me{}, err
	}
	return p.bot.GetMe(ctx)
}

func (p *pacedBot) GetChat(ctx context.Context, chat int64) (telegram.Chat, error) {
	if err := p.wait(ctx); err != nil {
		return telegram.Chat{}, err
	}
	c, err := p.bot.GetChat(ctx, chat)
	return c, p.observe(chat, err)
}

func (p *pacedBot) GetChatMember(ctx context.Context, chat, user int64) (telegram.Member, error) {
	if err := p.wait(ctx); err != nil {
		return telegram.Member{}, err
	}
	m, err := p.bot.GetChatMember(ctx, chat, user)
	return m, p.observe(chat, err)
}

func (p *pacedBot) CreateJoinLink(ctx context.Context, chat int64, name string, expires time.Time) (string, error) {
	if err := p.wait(ctx); err != nil {
		return "", err
	}
	link, err := p.bot.CreateJoinLink(ctx, chat, name, expires)
	return link, p.observe(chat, err)
}

func (p *pacedBot) RevokeLink(ctx context.Context, chat int64, link string) error {
	if err := p.wait(ctx); err != nil {
		return err
	}
	return p.observe(chat, p.bot.RevokeLink(ctx, chat, link))
}

func (p *pacedBot) Approve(ctx context.Context, chat, user int64) error {
	if err := p.wait(ctx); err != nil {
		return err
	}
	return p.observe(chat, p.bot.Approve(ctx, chat, user))
}

func (p *pacedBot) Decline(ctx context.Context, chat, user int64) error {
	if err := p.wait(ctx); err != nil {
		return err
	}
	return p.observe(chat, p.bot.Decline(ctx, chat, user))
}

func (p *pacedBot) Ban(ctx context.Context, chat, user int64) error {
	if err := p.wait(ctx); err != nil {
		return err
	}
	return p.observe(chat, p.bot.Ban(ctx, chat, user))
}

func (p *pacedBot) Unban(ctx context.Context, chat, user int64) error {
	if err := p.wait(ctx); err != nil {
		return err
	}
	return p.observe(chat, p.bot.Unban(ctx, chat, user))
}
