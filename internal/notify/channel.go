package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/notify/telegram"
)

// Channel timings (docs/decisions/notifier.md, "Identity and membership").
const (
	// reconcileEvery bounds how late a committed revocation reaches
	// Telegram (the contract allows 10 s per user).
	reconcileEvery = time.Second
	reconcileBatch = 50
	// retryFailedAfter is the backoff of a failed link step and the first
	// backoff of a failed removal, which doubles per failure up to
	// retryFailedMax; failed removals are retried only while the bot has
	// its rights.
	retryFailedAfter = 5 * time.Second
	retryFailedMax   = 5 * time.Minute
	// linkTTL is the life of a per-user join-request link.
	linkTTL = 24 * time.Hour
	// checkRightsEvery is the period of the token probe and rights check.
	checkRightsEvery = time.Minute
	// haltedProbeEvery is the period while the sender does not run. Sending
	// must resume within 60 s of the token working again, which a probe
	// every minute misses by the poll and the dispatch that follow it.
	haltedProbeEvery = 30 * time.Second
	checkPoll        = time.Second
)

// Rights failure reasons shown to the admin.
const (
	reasonNoChannel  = "no channel configured"
	reasonNotChannel = "the configured chat is not a channel"
	reasonPublic     = "public channel: membership cannot be controlled"
	reasonRights     = "the bot needs administrator rights to post messages, invite users and restrict members"
)

// checkRights checks the configured channel: it must be a private channel
// in which the bot is an administrator that can post, invite and
// restrict. The result is stored for the channel it was made for; channel
// deliveries are not claimed while it fails.
func (m *membership) checkRights(ctx context.Context, me telegram.Me) error {
	settings, err := m.q.ChannelSettings(ctx)
	if err != nil {
		return err
	}
	var title, reason string
	var rights telegram.Member
	if !settings.ChannelChatID.Valid {
		// No channel: no stale rights of an earlier one stay valid.
		return m.saveRights(ctx, settings.ChannelChatID, "", rights, reasonNoChannel)
	}
	chatID := settings.ChannelChatID.Int64
	chat, err := m.bot.GetChat(ctx, chatID)
	switch {
	case err != nil:
		reason = telegram.AsError(err).Reason()
	case chat.Type != "channel":
		reason = reasonNotChannel
	case chat.Username != "":
		reason = reasonPublic
	default:
		title = chat.Title
		if rights, err = m.bot.GetChatMember(ctx, chatID, me.ID); err != nil {
			reason = telegram.AsError(err).Reason()
		} else if rights.Status != telegram.StatusAdministrator || !rights.CanPostMessages ||
			!rights.CanInviteUsers || !rights.CanRestrictMembers {
			reason = reasonRights
		}
	}
	if reason != "" {
		m.logger.Warn("telegram channel rights check failed", "reason", reason)
	}
	return m.saveRights(ctx, settings.ChannelChatID, title, rights, reason)
}

// saveRights stores a rights check for the channel it was made for.
func (m *membership) saveRights(ctx context.Context, channel pgtype.Int8, title string, rights telegram.Member, reason string) error {
	raw, err := json.Marshal(rights)
	if err != nil {
		return err
	}
	return m.q.SaveChannelRights(ctx, notifydb.SaveChannelRightsParams{
		Title: pgtype.Text{String: title, Valid: title != ""}, Rights: raw, RightsOk: reason == "",
		RightsError: pgtype.Text{String: reason, Valid: reason != ""}, ChannelChatID: channel,
	})
}

// runReconciler reconciles every reconcileEvery while the leader may act.
func (m *membership) runReconciler(ctx context.Context) {
	tick := time.NewTicker(reconcileEvery)
	defer tick.Stop()
	for {
		if m.ready() {
			if err := m.reconcile(ctx); err != nil && ctx.Err() == nil {
				m.failed("reconcile", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// reconcile moves memberships whose identity, grant or request no longer
// holds to removing, then works one batch: links for new requests,
// expired links, removals, and retries of failed removals.
func (m *membership) reconcile(ctx context.Context) error {
	now := m.clock.Now()
	if _, err := m.q.MarkMembershipsRemoving(ctx, timestamptz(now)); err != nil {
		return err
	}
	rows, err := m.q.MembershipsToReconcile(ctx, notifydb.MembershipsToReconcileParams{
		RetryBefore: timestamptz(now.Add(-retryFailedAfter)), BackingOff: m.backingOff(now),
		Now: timestamptz(now), Batch: reconcileBatch,
	})
	if err != nil {
		return err
	}
	for _, r := range rows {
		m.mu.Lock()
		err := m.reconcileOne(ctx, r)
		m.mu.Unlock()
		if errors.Is(err, errNotReady) {
			return nil // resumed once the term is proven and the sender runs
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (m *membership) reconcileOne(ctx context.Context, r notifydb.MembershipsToReconcileRow) error {
	switch r.State {
	case "link_requested":
		return m.issueLink(ctx, r)
	case "link_issued":
		return m.settleExpiredLink(ctx, r)
	}
	return m.remove(ctx, r)
}

// backingOff lists the failed removals whose backoff has not passed at
// now; an entry is forgotten when its removal succeeds.
func (m *membership) backingOff(now time.Time) []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]int64, 0, len(m.backoff))
	for id, b := range m.backoff {
		if now.Before(b.next) {
			ids = append(ids, id)
		}
	}
	return ids
}

// removalFailed doubles the removal's backoff, from retryFailedAfter up to
// retryFailedMax. Called with mu held.
func (m *membership) removalFailed(id int64) {
	b := m.backoff[id]
	b.failures++
	b.next = m.clock.Now().Add(min(retryFailedAfter<<(b.failures-1), retryFailedMax))
	m.backoff[id] = b
}

// settleExpiredLink ends a request whose link expired. The account may
// have joined through it while both the approval response and the member
// update were lost, so Telegram is asked first: a present account is
// confirmed (member, or removing without the grant), never banned; an
// absent one is removed the usual way.
func (m *membership) settleExpiredLink(ctx context.Context, r notifydb.MembershipsToReconcileRow) error {
	present, err := m.bot.GetChatMember(ctx, r.ChannelChatID, r.TelegramUserID)
	switch {
	case errors.Is(err, errNotReady) || ctx.Err() != nil:
		return err
	case err != nil:
		return m.q.LinkFailed(ctx, notifydb.LinkFailedParams{
			Reason: pgtype.Text{String: telegram.AsError(err).Reason(), Valid: true},
			Now:    timestamptz(m.clock.Now()), MembershipID: r.MembershipID,
		})
	case present.InChat():
		return m.confirm(ctx, r.MembershipID, r.TelegramUserID)
	}
	return m.q.ExpireMembershipLink(ctx, notifydb.ExpireMembershipLinkParams{
		Now: timestamptz(m.clock.Now()), MembershipID: r.MembershipID,
	})
}

// issueLink creates the user's join-request link. A failure is recorded
// on the row and retried after the backoff.
func (m *membership) issueLink(ctx context.Context, r notifydb.MembershipsToReconcileRow) error {
	expires := m.clock.Now().Add(linkTTL)
	link, err := m.bot.CreateJoinLink(ctx, r.ChannelChatID, "u:"+r.UserID.String()[:8], expires)
	if errors.Is(err, errNotReady) || ctx.Err() != nil {
		return err
	}
	if err != nil {
		return m.q.LinkFailed(ctx, notifydb.LinkFailedParams{
			Reason: pgtype.Text{String: telegram.AsError(err).Reason(), Valid: true},
			Now:    timestamptz(m.clock.Now()), MembershipID: r.MembershipID,
		})
	}
	return m.q.IssueMembershipLink(ctx, notifydb.IssueMembershipLinkParams{
		InviteLink: pgtype.Text{String: link, Valid: true}, LinkExpiresAt: timestamptz(expires),
		Now: timestamptz(m.clock.Now()), MembershipID: r.MembershipID,
	})
}

// remove revokes the link, bans and unbans the account (so it may rejoin
// later through a new link), and records removed only after Telegram
// confirms the account is gone. Any Telegram failure is revoke_failed,
// visible to the admin and retried after the backoff. Every call waits for
// readiness, so a removal interrupted by a stale term or a halt is left
// as it was and resumed later.
func (m *membership) remove(ctx context.Context, r notifydb.MembershipsToReconcileRow) error {
	fail := func(err error) error {
		if errors.Is(err, errNotReady) || ctx.Err() != nil {
			return err
		}
		m.removalFailed(r.MembershipID)
		return m.q.RevokeFailed(ctx, notifydb.RevokeFailedParams{
			Reason: pgtype.Text{String: telegram.AsError(err).Reason(), Valid: true},
			Now:    timestamptz(m.clock.Now()), MembershipID: r.MembershipID,
		})
	}
	var linkErr error
	if r.InviteLink.Valid && r.LinkExpiresAt.Time.After(m.clock.Now()) {
		linkErr = m.bot.RevokeLink(ctx, r.ChannelChatID, r.InviteLink.String)
		if errors.Is(linkErr, errNotReady) || ctx.Err() != nil {
			return linkErr
		}
		if linkErr == nil {
			if err := m.q.ClearInviteLink(ctx, r.MembershipID); err != nil {
				return err
			}
		}
	}
	if err := m.bot.Ban(ctx, r.ChannelChatID, r.TelegramUserID); err != nil {
		return fail(err)
	}
	if err := m.bot.Unban(ctx, r.ChannelChatID, r.TelegramUserID); err != nil {
		return fail(err)
	}
	present, err := m.bot.GetChatMember(ctx, r.ChannelChatID, r.TelegramUserID)
	switch {
	case err != nil:
		return fail(err)
	case present.InChat():
		return fail(&telegram.Error{Kind: telegram.Unknown, Description: "removal not confirmed"})
	case linkErr != nil:
		return fail(linkErr)
	}
	delete(m.backoff, r.MembershipID)
	return pgx.BeginFunc(ctx, m.db, func(tx pgx.Tx) error {
		q := m.q.WithTx(tx)
		user, err := q.MarkMembershipRemoved(ctx, notifydb.MarkMembershipRemovedParams{Now: timestamptz(m.clock.Now()), MembershipID: r.MembershipID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit(ctx, q, "channel.member.remove", user, map[string]any{"telegram_user_id": r.TelegramUserID})
	})
}

// checks runs the token probe and the channel rights check at the start
// of a term, every checkRightsEvery (haltedProbeEvery while the sender does
// not run), and whenever the admin changes the channel. A probe that
// succeeds while the sender is halted resumes it.
type checks struct {
	send    *sender
	members *membership
	clock   clock
	logger  *slog.Logger

	last    time.Time          // when the last check ran; zero before the first
	version pgtype.Timestamptz // the channel settings version it saw
}

func (c *checks) run(ctx context.Context, lease *Lease) {
	tick := time.NewTicker(checkPoll)
	defer tick.Stop()
	for {
		if lease.Wait(ctx) != nil {
			return
		}
		if err := c.tick(ctx); err != nil && ctx.Err() == nil {
			c.logger.Warn("telegram checks failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// tick runs the checks when they are due.
func (c *checks) tick(ctx context.Context) error {
	settings, err := c.send.q.ChannelSettings(ctx)
	if err != nil {
		return err
	}
	now, every := c.clock.Now(), checkRightsEvery
	if !c.send.running.Load() {
		every = haltedProbeEvery
	}
	if !c.last.IsZero() && now.Sub(c.last) < every && settings.UpdatedAt.Time.Equal(c.version.Time) {
		return nil
	}
	c.last, c.version = now, settings.UpdatedAt
	me, err := c.send.probe(ctx)
	if err != nil {
		if telegram.AsError(err).Kind != telegram.Halt {
			c.last = time.Time{} // a transient failure is retried at the next poll
		}
		return err
	}
	return c.members.checkRights(ctx, me)
}
