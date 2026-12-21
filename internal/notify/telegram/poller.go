package telegram

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// StartCommand is a "/start <token>" message (a binding deep link).
type StartCommand struct {
	UpdateID int64
	ChatID   int64
	ChatType string
	FromID   int64
	Username string
	// Token is the deep-link argument; empty when there was none.
	Token string
}

// JoinRequest is a request to join a chat through an invite link that
// creates join requests.
type JoinRequest struct {
	UpdateID int64
	ChatID   int64
	FromID   int64
	// InviteLink is the link used, empty when Telegram did not say.
	InviteLink string
}

// MemberChange is a change of another user's status in a chat where the
// bot is an administrator.
type MemberChange struct {
	UpdateID int64
	ChatID   int64
	UserID   int64
	Old, New Member
}

// Handler receives the updates the notifier asked for. Handlers run one
// at a time; delivery is at least once, so they must be idempotent.
type Handler interface {
	Start(ctx context.Context, s StartCommand)
	JoinRequest(ctx context.Context, r JoinRequest)
	MemberChanged(ctx context.Context, c MemberChange)
}

// Poller receives updates by long polling.
type Poller struct {
	b      *bot.Bot
	lastOK atomic.Int64
}

// NewPoller builds the update receiver: a long-poll client, handlers run
// one at a time, and only the update kinds the notifier handles (Telegram
// sends chat_member updates only when they are asked for explicitly).
func NewPoller(cfg Config, h Handler) (*Poller, error) {
	p := &Poller{}
	hc := newHTTPClient(cfg.Token, pollClientMax, 90*time.Second, cfg.Transport, &p.lastOK)
	b, err := bot.New(cfg.Token, bot.WithSkipGetMe(), bot.WithServerURL(cfg.APIURL),
		bot.WithHTTPClient(pollTimeout, hc), bot.WithErrorsHandler(cfg.ErrorsHandler),
		bot.WithNotAsyncHandlers(), bot.WithWorkers(1),
		bot.WithAllowedUpdates(bot.AllowedUpdates{models.AllowedUpdateMessage,
			models.AllowedUpdateChatJoinRequest, models.AllowedUpdateChatMember}),
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, u *models.Update) { dispatch(ctx, h, u) }))
	if err != nil {
		return nil, errors.New("telegram: build the update receiver")
	}
	p.b = b
	return p, nil
}

// Run polls until ctx ends and returns after the running handler did.
func (p *Poller) Run(ctx context.Context) { p.b.Start(ctx) }

// LastPoll is the time of the receiver's last successful Bot API answer,
// zero before the first one.
func (p *Poller) LastPoll() time.Time {
	ms := p.lastOK.Load()
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func dispatch(ctx context.Context, h Handler, u *models.Update) {
	switch {
	case u.Message != nil:
		if s, ok := startCommand(u.ID, u.Message); ok {
			h.Start(ctx, s)
		}
	case u.ChatJoinRequest != nil:
		r := JoinRequest{UpdateID: u.ID, ChatID: u.ChatJoinRequest.Chat.ID, FromID: u.ChatJoinRequest.From.ID}
		if l := u.ChatJoinRequest.InviteLink; l != nil {
			r.InviteLink = l.InviteLink
		}
		h.JoinRequest(ctx, r)
	case u.ChatMember != nil:
		c := u.ChatMember
		h.MemberChanged(ctx, MemberChange{UpdateID: u.ID, ChatID: c.Chat.ID, UserID: memberUserID(c.NewChatMember),
			Old: memberOf(c.OldChatMember), New: memberOf(c.NewChatMember)})
	}
}

// startCommand parses "/start <arg>" (also "/start@bot <arg>").
func startCommand(updateID int64, m *models.Message) (StartCommand, bool) {
	fields := strings.Fields(m.Text)
	if len(fields) == 0 || m.From == nil {
		return StartCommand{}, false
	}
	cmd, _, _ := strings.Cut(fields[0], "@")
	if cmd != "/start" {
		return StartCommand{}, false
	}
	s := StartCommand{UpdateID: updateID, ChatID: m.Chat.ID, ChatType: string(m.Chat.Type), FromID: m.From.ID, Username: m.From.Username}
	if len(fields) == 2 {
		s.Token = fields[1]
	}
	return s, true
}

// updateIDPattern finds the update ID in the library's decode errors
// ("error decode update <id>, ..."); nothing else of the message is used.
var updateIDPattern = regexp.MustCompile(`^error decode update ([0-9]+),`)

// NewErrorsHandler is the library's errors handler. Library errors can
// carry raw update or response JSON (a "/start <binding token>" text, for
// one), so it logs only the error class and, for an update that failed to
// decode, its ID: never the message.
func NewErrorsHandler(logger *slog.Logger) bot.ErrorsHandler {
	return func(err error) {
		attrs := []any{"class", errorClass(err)}
		if m := updateIDPattern.FindStringSubmatch(err.Error()); m != nil {
			if id, perr := strconv.ParseInt(m[1], 10, 64); perr == nil {
				attrs = append(attrs, "update_id", id)
			}
		}
		logger.Warn("telegram library error", attrs...)
	}
}

func errorClass(err error) string {
	var tooMany *bot.TooManyRequestsError
	var transport *transportError
	switch {
	case errors.As(err, &tooMany):
		return "too_many_requests"
	case errors.Is(err, bot.ErrorUnauthorized):
		return "unauthorized"
	case errors.Is(err, bot.ErrorNotFound):
		return "not_found"
	case errors.Is(err, bot.ErrorConflict):
		return "conflict"
	case errors.Is(err, bot.ErrorForbidden):
		return "forbidden"
	case errors.Is(err, bot.ErrorBadRequest):
		return "bad_request"
	case errors.As(err, &transport):
		return "transport"
	case updateIDPattern.MatchString(err.Error()) || strings.HasPrefix(err.Error(), "error decode"):
		return "decode"
	}
	return "other"
}
