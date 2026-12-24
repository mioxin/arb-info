package notify

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/notify/telegram"
)

// Bot replies to /start.
const (
	replyLinked         = "Linked to ArbAnalytics user "
	replyBoundElsewhere = "This Telegram account is already linked to another ArbAnalytics user"
	replyInvalidLink    = "This link is invalid, expired or already used. Request a new one in ArbAnalytics."
)

// readyPoll is how often a held update re-checks whether it may proceed.
const readyPoll = 100 * time.Millisecond

// replyTries bounds how many per-chat intervals a confirmation reply
// waits for its chat; update handling is serial, so it never waits long.
const replyTries = 3

// membership owns the Telegram identities on the leader: it handles the
// updates (/start bindings, join requests, member changes; this file) and
// reconciles channel membership with PostgreSQL (channel.go). Membership
// changes run one at a time on the leader.
type membership struct {
	db db
	q  *notifydb.Queries
	// bot paces every call through the sender's limits and readiness.
	bot    *pacedBot
	limits *limits
	clock  clock
	logger *slog.Logger
	// ready reports whether Telegram calls may be made: the term is
	// proven and the sender is not halted.
	ready func() bool

	// mu serializes the Telegram steps of update handlers and the
	// reconciler. DB state transitions are not serialized by it: every
	// membership UPDATE is conditional on the row's state instead.
	mu sync.Mutex
	// backoff holds failed removals back, doubling per failure; it lives
	// for the term, which restarts it at retryFailedAfter.
	backoff map[int64]retry
}

// retry is the backoff state of one failed removal.
type retry struct {
	failures int
	next     time.Time
}

var _ telegram.Handler = (*membership)(nil)

// newMembership builds the membership side over the sender's limits and
// readiness, so both share the bot's budget and stop together.
func newMembership(d db, bot telegram.Bot, send *sender, logger *slog.Logger) *membership {
	return &membership{
		db: d, q: notifydb.New(d), limits: send.limits, clock: send.clock, logger: logger, ready: send.ready,
		bot:     &pacedBot{bot: bot, limits: send.limits, clock: send.clock, ready: send.ready},
		backoff: make(map[int64]retry),
	}
}

// waitReady holds an update through a stale term or a halted sender, so
// it is handled once the leader may act again; false when ctx ended.
func (m *membership) waitReady(ctx context.Context) bool {
	for !m.ready() {
		if m.clock.Sleep(ctx, readyPoll) != nil {
			return false
		}
	}
	return ctx.Err() == nil
}

// failed logs a failed update or reconciliation step. Errors are
// classified and token-free; update texts are never logged.
func (m *membership) failed(operation string, err error) {
	if err != nil {
		m.logger.Warn("telegram membership step failed", "operation", operation, "error", err)
	}
}

// audit records a notifier action on a platform user, who is also the actor.
func audit(ctx context.Context, q *notifydb.Queries, action string, user pgtype.UUID, detail map[string]any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return q.RecordAudit(ctx, notifydb.RecordAuditParams{Action: action, Target: user.String(), Detail: raw})
}

// Start binds the sender's private chat to the platform user whose
// one-time token the deep link carried. Only a private chat with
// from.id == chat.id counts. An account bound to another platform user is
// refused (audited); binding a new account replaces the user's old one
// (audited), and the reconciler then removes the old account from the
// channel.
func (m *membership) Start(ctx context.Context, s telegram.StartCommand) {
	if s.ChatType != "private" || s.ChatID != s.FromID || s.FromID <= 0 || s.Token == "" || !m.waitReady(ctx) {
		return
	}
	reply, err := m.bind(ctx, s)
	if err == nil {
		// Anyone can send /start with a bad token at will: that answer is
		// dropped when the chat is not ready, never waited for.
		err = m.reply(ctx, s.ChatID, reply, reply != replyInvalidLink)
	}
	m.failed("bind", err)
}

// reply answers in a private chat within the sender's per-chat limit and
// in-flight set. A reply that must not be lost waits a few per-chat
// intervals for its chat; otherwise, or after those, it is dropped.
func (m *membership) reply(ctx context.Context, chat int64, text string, wait bool) error {
	for try := 0; !m.limits.acquire(chat, false, m.clock.Now()); try++ {
		if !wait || try == replyTries {
			m.logger.Info("telegram reply dropped by the rate limits")
			return nil
		}
		if err := m.clock.Sleep(ctx, privateInterval); err != nil {
			return err
		}
	}
	defer m.limits.release(chat)
	_, err := m.bot.SendMessage(ctx, chat, text)
	return err
}

// bind consumes the token and writes the binding in one transaction, and
// returns the reply.
func (m *membership) bind(ctx context.Context, s telegram.StartCommand) (string, error) {
	digest := sha256.Sum256([]byte(s.Token))
	var reply string
	err := pgx.BeginFunc(ctx, m.db, func(tx pgx.Tx) error {
		q := m.q.WithTx(tx)
		owner, err := q.ConsumeBindingToken(ctx, notifydb.ConsumeBindingTokenParams{Now: timestamptz(m.clock.Now()), TokenHash: digest[:]})
		if errors.Is(err, pgx.ErrNoRows) {
			reply = replyInvalidLink
			return nil
		}
		if err != nil {
			return err
		}
		// Concurrent bindings of one account would race on its unique index.
		if err := q.LockTelegramAccount(ctx, s.FromID); err != nil {
			return err
		}
		elsewhere, err := q.AccountBoundElsewhere(ctx, notifydb.AccountBoundElsewhereParams{TelegramUserID: s.FromID, UserID: owner.UserID})
		if err != nil {
			return err
		}
		if elsewhere {
			reply = replyBoundElsewhere
			return audit(ctx, q, "telegram.bind_refused", owner.UserID, map[string]any{"telegram_user_id": s.FromID})
		}
		detail := map[string]any{"telegram_user_id": s.FromID}
		previous, err := q.BoundAccountForUpdate(ctx, owner.UserID)
		switch {
		case err == nil:
			detail["previous_telegram_user_id"] = previous
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if err := q.UpsertBinding(ctx, notifydb.UpsertBindingParams{
			UserID: owner.UserID, TelegramUserID: s.FromID, Username: pgtype.Text{String: s.Username, Valid: s.Username != ""},
		}); err != nil {
			return err
		}
		reply = replyLinked + owner.Username
		return audit(ctx, q, "telegram.bind", owner.UserID, detail)
	})
	return reply, err
}

// JoinRequest approves a join request only for the configured channel,
// from the Telegram account of a membership with an issued, unexpired
// link, whose user still holds the channel grant with that account bound;
// anything else is declined. The row becomes member only after Telegram
// confirms the approval. When the approval fails for any reason (a lost
// response, or "already a participant" for a request redelivered after
// the approval took effect), getChatMember settles it; a row it cannot
// settle stays link_issued for the member update of the join or the
// expired-link check.
func (m *membership) JoinRequest(ctx context.Context, r telegram.JoinRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.waitReady(ctx) {
		return
	}
	id, err := m.q.IssuedMembershipForJoin(ctx, notifydb.IssuedMembershipForJoinParams{
		TelegramUserID: r.FromID, ChatID: r.ChatID, Now: timestamptz(m.clock.Now()), InviteLink: r.InviteLink,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = m.bot.Decline(ctx, r.ChatID, r.FromID)
	case err == nil:
		err = m.approve(ctx, id, r)
	}
	m.failed("join request", err)
}

func (m *membership) approve(ctx context.Context, id int64, r telegram.JoinRequest) error {
	err := m.bot.Approve(ctx, r.ChatID, r.FromID)
	if errors.Is(err, errNotReady) || ctx.Err() != nil {
		return err
	}
	if err != nil {
		m.failed("approve", err)
		present, err := m.bot.GetChatMember(ctx, r.ChatID, r.FromID)
		if err != nil || !present.InChat() {
			return err
		}
	}
	return m.confirm(ctx, id, r.FromID)
}

// confirm records a membership Telegram confirmed (audited).
func (m *membership) confirm(ctx context.Context, id, account int64) error {
	return pgx.BeginFunc(ctx, m.db, func(tx pgx.Tx) error {
		q := m.q.WithTx(tx)
		row, err := q.ConfirmMember(ctx, notifydb.ConfirmMemberParams{Now: timestamptz(m.clock.Now()), MembershipID: id})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.State != "member") {
			return nil
		}
		if err != nil {
			return err
		}
		return audit(ctx, q, "channel.member.add", row.UserID, map[string]any{"telegram_user_id": account})
	})
}

// MemberChanged handles another account joining the configured channel:
// a change from outside the chat (left or kicked) to member or restricted.
// Other changes, such as an admin demoting a co-admin or lifting a
// restriction, are not joins and are ignored. An account without an open
// membership row is untracked: it is removed (ban, then unban) and
// audited. An account whose link was issued is tracked even before the
// approval was confirmed: Telegram is asked, and a present member is
// recorded, never banned. Removals of tracked accounts are the
// reconciler's.
func (m *membership) MemberChanged(ctx context.Context, c telegram.MemberChange) {
	if !c.New.InChat() || c.Old.InChat() ||
		(c.New.Status != telegram.StatusMember && c.New.Status != telegram.StatusRestricted) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.waitReady(ctx) {
		return
	}
	settings, err := m.q.ChannelSettings(ctx)
	if err != nil || !settings.ChannelChatID.Valid || settings.ChannelChatID.Int64 != c.ChatID {
		m.failed("member update", err)
		return
	}
	row, err := m.q.OpenMembershipOfAccount(ctx, c.UserID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = m.removeUntracked(ctx, c.ChatID, c.UserID)
	case err == nil && row.State == "link_issued":
		var present telegram.Member
		if present, err = m.bot.GetChatMember(ctx, c.ChatID, c.UserID); err == nil && present.InChat() {
			err = m.confirm(ctx, row.MembershipID, c.UserID)
		}
	}
	m.failed("member update", err)
}

// removeUntracked removes an untracked account. Its current status is
// asked first, so a replayed update never removes an account promoted to
// administrator meanwhile.
func (m *membership) removeUntracked(ctx context.Context, chat, account int64) error {
	present, err := m.bot.GetChatMember(ctx, chat, account)
	if err != nil {
		return err
	}
	switch present.Status {
	case telegram.StatusMember, telegram.StatusRestricted:
		if err := m.bot.Ban(ctx, chat, account); err != nil {
			return err
		}
	case telegram.StatusKicked:
		// A ban left over from an interrupted removal: lift it.
	default:
		return nil
	}
	if err := m.bot.Unban(ctx, chat, account); err != nil {
		return err
	}
	detail, err := json.Marshal(map[string]int64{"telegram_user_id": account})
	if err != nil {
		return err
	}
	return m.q.RecordAudit(ctx, notifydb.RecordAuditParams{
		Action: "channel.member.untracked_removed", Target: strconv.FormatInt(account, 10), Detail: detail,
	})
}
