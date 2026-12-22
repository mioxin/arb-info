package notifyapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

// Channel membership states this package tells apart; the notifier makes
// every change after link_requested.
const (
	stateNone         = "none"
	stateLinkIssued   = "link_issued"
	stateRemoving     = "removing"
	stateRevokeFailed = "revoke_failed"
)

type membershipJSON struct {
	// State is none before the first request, then the membership's state.
	State          string `json:"state"`
	TelegramUserID *int64 `json:"telegram_user_id"`
	// InviteLink is the caller's own join-request link while it is usable.
	InviteLink    *string    `json:"invite_link"`
	LinkExpiresAt *time.Time `json:"link_expires_at"`
	LastError     *string    `json:"last_error"`
	CreatedAt     *time.Time `json:"created_at"`
	UpdatedAt     *time.Time `json:"updated_at"`
}

func renderMembership(m notifyapidb.LatestMembershipRow) membershipJSON {
	out := membershipJSON{
		State: m.State, TelegramUserID: &m.TelegramUserID, LastError: textPtr(m.LastError),
		CreatedAt: timePtr(m.CreatedAt), UpdatedAt: timePtr(m.UpdatedAt),
	}
	if m.State == stateLinkIssued {
		out.InviteLink, out.LinkExpiresAt = textPtr(m.InviteLink), timePtr(m.LinkExpiresAt)
	}
	return out
}

func (a *API) getMembership(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	var row notifyapidb.LatestMembershipRow
	err := a.op(r, func(ctx context.Context) (err error) {
		row, err = a.q.LatestMembership(ctx, p.UserID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return writeJSON(w, http.StatusOK, membershipJSON{State: stateNone})
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, renderMembership(row))
}

// joinChannel asks the notifier for a join-request link to the private
// channel: 201 for a new request, 200 while one is open already. The grant
// and the binding may change right after the check; the notifier re-checks
// both before it issues the link and before it approves the join.
//
// A new request needs the bot's confirmed rights in the channel: a
// membership of a channel the bot cannot manage could never be removed
// and would block the correction of a mistyped channel. An open request
// is answered as it is, whatever the rights are now.
func (a *API) joinChannel(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	if !p.HasGrant(access.GrantChannel) {
		return errForbidden
	}
	if err := spend(a.ChangeLimit, p); err != nil {
		return err
	}
	status := http.StatusOK
	var row notifyapidb.LatestMembershipRow
	err := a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) error {
		// The settings row is locked first, here and in putChannel: the
		// order decides which channel the membership belongs to, and a
		// common first lock leaves no room for a deadlock.
		channel, err := q.ShareChannelForJoin(ctx)
		if err != nil {
			return err
		}
		if !channel.ChannelChatID.Valid {
			return refuse(http.StatusConflict, "no Telegram channel is configured")
		}
		binding, err := q.GetBinding(ctx, p.UserID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if binding.State != "active" {
			return refuse(http.StatusConflict, "link your Telegram account and start the bot first")
		}
		var id int64
		created := false
		if channel.Ready {
			id, err = q.InsertMembership(ctx, notifyapidb.InsertMembershipParams{
				UserID: p.UserID, TelegramUserID: binding.TelegramUserID,
			})
			created = err == nil
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		row, err = q.LatestMembership(ctx, p.UserID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if created {
			status = http.StatusCreated
			return audit(ctx, q, p.UserID, "channel.join_request", p.UserID.String(),
				map[string]any{"membership_id": id, "telegram_user_id": binding.TelegramUserID, "channel_chat_id": channel.ChannelChatID.Int64})
		}
		// Nothing was inserted. The caller's own open request for the same
		// account is the answer.
		switch row.State {
		case "link_requested", stateLinkIssued, "member":
			if row.TelegramUserID == binding.TelegramUserID {
				return nil
			}
		}
		if !channel.Ready {
			return refuse(http.StatusConflict, "the channel is not ready yet: the bot's rights in it are not confirmed; try again later")
		}
		// An open row stopped the insert (a removal under way, a previous
		// account, the account's previous owner) and has to end first.
		return refuse(http.StatusConflict, "a previous channel membership is still being removed; try again later")
	})
	if err != nil {
		return err
	}
	return writeJSON(w, status, renderMembership(row))
}

type memberJSON struct {
	MembershipID   int64      `json:"membership_id"`
	UserID         string     `json:"user_id"`
	Username       string     `json:"username"`
	TelegramUserID int64      `json:"telegram_user_id"`
	State          string     `json:"state"`
	LinkExpiresAt  *time.Time `json:"link_expires_at"`
	LastError      *string    `json:"last_error"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// listMembers lists the memberships for the admin, removed ones until the
// notifier purges them.
func (a *API) listMembers(w http.ResponseWriter, r *http.Request, _ access.Principal) error {
	after, limit, err := idPage(r)
	if err != nil {
		return err
	}
	var rows []notifyapidb.ListMembersRow
	if err := a.op(r, func(ctx context.Context) (err error) {
		rows, err = a.q.ListMembers(ctx, notifyapidb.ListMembersParams{AfterID: after, RowLimit: int32(limit + 1)})
		return err
	}); err != nil {
		return err
	}
	list, next := pageOf(rows, limit, func(m notifyapidb.ListMembersRow) memberJSON {
		return memberJSON{
			MembershipID: m.MembershipID, UserID: m.UserID.String(), Username: m.Username,
			TelegramUserID: m.TelegramUserID, State: m.State, LinkExpiresAt: timePtr(m.LinkExpiresAt),
			LastError: textPtr(m.LastError), CreatedAt: m.CreatedAt.Time, UpdatedAt: m.UpdatedAt.Time,
		}
	}, func(m notifyapidb.ListMembersRow) string { return strconv.FormatInt(m.MembershipID, 10) })
	return writeJSON(w, http.StatusOK, struct {
		Members []memberJSON `json:"members"`
		Next    *string      `json:"next"`
	}{list, next})
}
