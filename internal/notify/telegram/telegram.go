// Package telegram is the notifier's narrow adapter over the Telegram Bot
// API (github.com/go-telegram/bot): a classified, token-redacting client
// for the calls the notifier makes, and a long-polling update receiver.
// Nothing outside this package sees the library or the token.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// DefaultAPIURL is the public Bot API.
const DefaultAPIURL = "https://api.telegram.org"

// SendTimeout bounds one Bot API call of the sender instance.
const SendTimeout = 10 * time.Second

// Poll timings of the update receiver: Telegram holds a getUpdates call
// for up to pollTimeout; the client waits a little longer.
const (
	pollTimeout   = 30 * time.Second
	pollClientMax = 35 * time.Second
)

// Me is the bot's own identity.
type Me struct {
	ID       int64
	Username string
}

// Chat is what the notifier needs to know about a chat.
type Chat struct {
	ID       int64
	Type     string
	Title    string
	Username string
}

// Member statuses (Bot API ChatMember.status).
const (
	StatusCreator       = "creator"
	StatusAdministrator = "administrator"
	StatusMember        = "member"
	StatusRestricted    = "restricted"
	StatusLeft          = "left"
	StatusKicked        = "kicked"
)

// Member is a user's status in a chat, with the administrator rights the
// notifier depends on.
type Member struct {
	Status             string `json:"status"`
	CanPostMessages    bool   `json:"can_post_messages"`
	CanInviteUsers     bool   `json:"can_invite_users"`
	CanRestrictMembers bool   `json:"can_restrict_members"`
}

// InChat reports whether the status is a present member of any kind.
func (m Member) InChat() bool {
	switch m.Status {
	case StatusCreator, StatusAdministrator, StatusMember, StatusRestricted:
		return true
	}
	return false
}

// Bot is the set of Bot API calls the notifier makes. Every error it
// returns is an *Error.
type Bot interface {
	SendMessage(ctx context.Context, chatID int64, text string) (messageID int64, err error)
	GetMe(ctx context.Context) (Me, error)
	GetChat(ctx context.Context, chatID int64) (Chat, error)
	GetChatMember(ctx context.Context, chatID, userID int64) (Member, error)
	CreateJoinLink(ctx context.Context, chatID int64, name string, expires time.Time) (link string, err error)
	RevokeLink(ctx context.Context, chatID int64, link string) error
	Approve(ctx context.Context, chatID, userID int64) error
	Decline(ctx context.Context, chatID, userID int64) error
	Ban(ctx context.Context, chatID, userID int64) error
	Unban(ctx context.Context, chatID, userID int64) error
}

// Config configures both library instances.
type Config struct {
	// Token is the bot token; it never leaves this package's clients.
	Token string
	// APIURL is the Bot API base URL (DefaultAPIURL unless overridden for
	// a loopback fake).
	APIURL string
	// Transport replaces the HTTP transport; tests inject dial failures.
	Transport http.RoundTripper
	// ErrorsHandler receives the library's own errors (polling, decoding);
	// NewErrorsHandler builds the redacting one.
	ErrorsHandler bot.ErrorsHandler
}

// tokenShape is a Bot API token: the bot's numeric ID, a colon and the
// secret.
var tokenShape = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,100}$`)

// ReadToken reads the bot token from a file (a Kubernetes or Compose secret
// mount). Errors never contain the file's content.
func ReadToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("telegram: read the bot token file: %w", errors.Unwrap(err))
	}
	token := strings.TrimSpace(string(raw))
	if !tokenShape.MatchString(token) {
		return "", errors.New("telegram: the bot token file does not hold a bot token")
	}
	return token, nil
}

// CheckAPIURL accepts the default Bot API URL, or an override only when
// insecure overrides are allowed and the host is a loopback IP literal:
// the token is sent in every request path, so it must never go to another
// host, and a name such as localhost would trust name resolution.
func CheckAPIURL(raw string, allowInsecure bool) (string, error) {
	if raw == "" || raw == DefaultAPIURL {
		return DefaultAPIURL, nil
	}
	if !allowInsecure {
		return "", errors.New("telegram: TELEGRAM_API_URL override needs TELEGRAM_ALLOW_INSECURE_API_URL=1")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("telegram: TELEGRAM_API_URL must be a bare http(s) origin")
	}
	if !isLoopback(u.Hostname()) {
		return "", errors.New("telegram: a TELEGRAM_API_URL override must be a loopback IP address")
	}
	return strings.TrimSuffix(raw, "/"), nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Client is the classified Bot API client. Its errors are *Error values
// whose messages never contain the token.
type Client struct {
	b *bot.Bot
	r redactor
}

var _ Bot = (*Client)(nil)

// NewClient builds the sender instance: no GetMe at construction (the
// notifier probes explicitly), a client timeout of SendTimeout and a
// short idle timeout, so a send is never written to a stale keep-alive
// connection that the server already closed.
func NewClient(cfg Config) (*Client, error) {
	hc := newHTTPClient(cfg.Token, SendTimeout, 10*time.Second, cfg.Transport, nil)
	b, err := bot.New(cfg.Token, bot.WithSkipGetMe(), bot.WithServerURL(cfg.APIURL),
		bot.WithHTTPClient(SendTimeout, hc), bot.WithErrorsHandler(cfg.ErrorsHandler))
	if err != nil {
		return nil, errors.New("telegram: build the sender client")
	}
	return &Client{b: b, r: redactor{token: cfg.Token}}, nil
}

// call runs one method with a call record in its context, so the
// transport can report whether the request was written and the response
// status, and classifies the result.
func call[T any](ctx context.Context, c *Client, method string, fn func(context.Context) (T, error)) (T, error) {
	rec := &callRecord{}
	v, err := fn(withCallRecord(ctx, rec))
	if err != nil {
		return v, classify(method, err, rec.snapshot(), c.r)
	}
	return v, nil
}

func (c *Client) SendMessage(ctx context.Context, chatID int64, text string) (int64, error) {
	m, err := call(ctx, c, "sendMessage", func(ctx context.Context) (*models.Message, error) {
		return c.b.SendMessage(ctx, &bot.SendMessageParams{ChatID: chatID, Text: text,
			LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: bot.True()}})
	})
	if err != nil {
		return 0, err
	}
	if m == nil || m.ID == 0 {
		// ok:true without a message ID cannot be recorded as sent.
		return 0, &Error{Kind: Unknown, Method: "sendMessage", Description: "no message_id in the response"}
	}
	return int64(m.ID), nil
}

func (c *Client) GetMe(ctx context.Context) (Me, error) {
	me, err := call(ctx, c, "getMe", c.b.GetMe)
	if err != nil {
		return Me{}, err
	}
	if me == nil || me.ID == 0 {
		return Me{}, &Error{Kind: Unknown, Method: "getMe", Description: "missing bot identity"}
	}
	return Me{ID: me.ID, Username: me.Username}, nil
}

func (c *Client) GetChat(ctx context.Context, chatID int64) (Chat, error) {
	ch, err := call(ctx, c, "getChat", func(ctx context.Context) (*models.ChatFullInfo, error) {
		return c.b.GetChat(ctx, &bot.GetChatParams{ChatID: chatID})
	})
	if err != nil {
		return Chat{}, err
	}
	if ch == nil || ch.ID != chatID {
		return Chat{}, &Error{Kind: Unknown, Method: "getChat", Description: "unexpected chat identity"}
	}
	if ch.Username == "" && len(ch.ActiveUsernames) > 0 {
		ch.Username = ch.ActiveUsernames[0]
	}
	return Chat{ID: ch.ID, Type: string(ch.Type), Title: ch.Title, Username: ch.Username}, nil
}

func (c *Client) GetChatMember(ctx context.Context, chatID, userID int64) (Member, error) {
	m, err := call(ctx, c, "getChatMember", func(ctx context.Context) (*models.ChatMember, error) {
		return c.b.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: userID})
	})
	if err != nil {
		return Member{}, err
	}
	if m == nil || memberUserID(*m) != userID || userID == 0 {
		return Member{}, &Error{Kind: Unknown, Method: "getChatMember", Description: "unexpected member identity"}
	}
	return memberOf(*m), nil
}

func (c *Client) CreateJoinLink(ctx context.Context, chatID int64, name string, expires time.Time) (string, error) {
	l, err := call(ctx, c, "createChatInviteLink", func(ctx context.Context) (*models.ChatInviteLink, error) {
		return c.b.CreateChatInviteLink(ctx, &bot.CreateChatInviteLinkParams{
			ChatID: chatID, Name: name, ExpireDate: int(expires.Unix()), CreatesJoinRequest: true,
		})
	})
	if err != nil {
		return "", err
	}
	if l == nil || l.InviteLink == "" {
		return "", &Error{Kind: Unknown, Method: "createChatInviteLink", Description: "missing invite link"}
	}
	return l.InviteLink, nil
}

func (c *Client) RevokeLink(ctx context.Context, chatID int64, link string) error {
	_, err := call(ctx, c, "revokeChatInviteLink", func(ctx context.Context) (*models.ChatInviteLink, error) {
		return c.b.RevokeChatInviteLink(ctx, &bot.RevokeChatInviteLinkParams{ChatID: chatID, InviteLink: link})
	})
	return err
}

func (c *Client) Approve(ctx context.Context, chatID, userID int64) error {
	ok, err := call(ctx, c, "approveChatJoinRequest", func(ctx context.Context) (bool, error) {
		return c.b.ApproveChatJoinRequest(ctx, &bot.ApproveChatJoinRequestParams{ChatID: chatID, UserID: userID})
	})
	if err == nil && !ok {
		return &Error{Kind: Unknown, Method: "approveChatJoinRequest", Description: "operation was not confirmed"}
	}
	return err
}

func (c *Client) Decline(ctx context.Context, chatID, userID int64) error {
	ok, err := call(ctx, c, "declineChatJoinRequest", func(ctx context.Context) (bool, error) {
		return c.b.DeclineChatJoinRequest(ctx, &bot.DeclineChatJoinRequestParams{ChatID: chatID, UserID: userID})
	})
	if err == nil && !ok {
		return &Error{Kind: Unknown, Method: "declineChatJoinRequest", Description: "operation was not confirmed"}
	}
	return err
}

func (c *Client) Ban(ctx context.Context, chatID, userID int64) error {
	ok, err := call(ctx, c, "banChatMember", func(ctx context.Context) (bool, error) {
		return c.b.BanChatMember(ctx, &bot.BanChatMemberParams{ChatID: chatID, UserID: userID})
	})
	if err == nil && !ok {
		return &Error{Kind: Unknown, Method: "banChatMember", Description: "operation was not confirmed"}
	}
	return err
}

// Unban lifts a ban only if there is one, so it never adds a user.
func (c *Client) Unban(ctx context.Context, chatID, userID int64) error {
	ok, err := call(ctx, c, "unbanChatMember", func(ctx context.Context) (bool, error) {
		return c.b.UnbanChatMember(ctx, &bot.UnbanChatMemberParams{ChatID: chatID, UserID: userID, OnlyIfBanned: true})
	})
	if err == nil && !ok {
		return &Error{Kind: Unknown, Method: "unbanChatMember", Description: "operation was not confirmed"}
	}
	return err
}

// memberOf flattens the library's per-status member types.
func memberOf(m models.ChatMember) Member {
	out := Member{Status: string(m.Type)}
	if a := m.Administrator; a != nil {
		out.CanPostMessages, out.CanInviteUsers, out.CanRestrictMembers = a.CanPostMessages, a.CanInviteUsers, a.CanRestrictMembers
	}
	if r := m.Restricted; r != nil && !r.IsMember {
		// A restricted user who is not a member is not in the chat.
		out.Status = StatusLeft
	}
	return out
}

// memberUserID is the user a member record is about.
func memberUserID(m models.ChatMember) int64 {
	var u *models.User
	switch {
	case m.Owner != nil:
		u = m.Owner.User
	case m.Administrator != nil:
		return m.Administrator.User.ID
	case m.Member != nil:
		u = m.Member.User
	case m.Restricted != nil:
		u = m.Restricted.User
	case m.Left != nil:
		u = m.Left.User
	case m.Banned != nil:
		u = m.Banned.User
	}
	if u == nil {
		return 0
	}
	return u.ID
}
