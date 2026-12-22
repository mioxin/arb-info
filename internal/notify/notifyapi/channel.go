package notifyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

type channelJSON struct {
	ChannelChatID *int64    `json:"channel_chat_id"`
	UpdatedAt     time.Time `json:"updated_at"`
	// The notifier's check of the configured channel; RightsCheckedAt is
	// null until it has checked this one.
	ChannelTitle    *string         `json:"channel_title"`
	Rights          json.RawMessage `json:"rights"`
	RightsOK        bool            `json:"rights_ok"`
	RightsError     *string         `json:"rights_error"`
	RightsCheckedAt *time.Time      `json:"rights_checked_at"`
	SenderState     string          `json:"sender_state"`
	SenderError     *string         `json:"sender_error"`
	SenderCheckedAt *time.Time      `json:"sender_checked_at"`
}

func (a *API) getChannel(w http.ResponseWriter, r *http.Request, _ access.Principal) error {
	var row notifyapidb.GetChannelRow
	if err := a.op(r, func(ctx context.Context) (err error) {
		row, err = a.q.GetChannel(ctx)
		return err
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, renderChannel(row))
}

func renderChannel(row notifyapidb.GetChannelRow) channelJSON {
	out := channelJSON{
		ChannelChatID: intPtr(row.ChannelChatID), UpdatedAt: row.UpdatedAt.Time,
		SenderState: row.SenderState, SenderError: textPtr(row.SenderError), SenderCheckedAt: timePtr(row.SenderCheckedAt),
	}
	// A check older than the last change is of another channel. PostgreSQL
	// sets both times, so no clock skew blurs the comparison.
	if row.RightsCheckedAt.Valid && !row.RightsCheckedAt.Time.Before(row.UpdatedAt.Time) {
		out.ChannelTitle, out.Rights = textPtr(row.ChannelTitle), row.Rights
		out.RightsOK, out.RightsError = row.RightsOk, textPtr(row.RightsError)
		out.RightsCheckedAt = timePtr(row.RightsCheckedAt)
	}
	return out
}

// putChannel sets, changes or clears (null) the private channel. Open
// memberships carry no channel of their own, so the channel may change
// only once every one of them is removed: otherwise the members of the old
// channel would keep their access and count as tracked in the new one
// (docs/decisions/notifier.md, "Channel change").
func (a *API) putChannel(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	var req struct {
		ChannelChatID json.RawMessage `json:"channel_chat_id"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	want, err := parseChannelID(req.ChannelChatID)
	if err != nil {
		return err
	}
	var row notifyapidb.GetChannelRow
	err = a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) error {
		current, err := q.LockChannelForChange(ctx)
		if err != nil {
			return err
		}
		if current != want {
			open, err := q.OpenMembershipExists(ctx)
			if err != nil {
				return err
			}
			if open {
				return refuse(http.StatusConflict,
					"the channel still has members: remove the channel grants and wait until every member is removed, then change the channel")
			}
			if err := q.SetChannel(ctx, notifyapidb.SetChannelParams{ChannelChatID: want, UpdatedBy: p.UserID}); err != nil {
				return err
			}
			if err := audit(ctx, q, p.UserID, "channel.set", "telegram_channel",
				map[string]any{"channel_chat_id": intPtr(want), "previous": intPtr(current)}); err != nil {
				return err
			}
		}
		row, err = q.GetChannel(ctx)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, renderChannel(row))
}

// parseChannelID reads a channel's chat ID or null. Channel IDs are
// negative; a positive one is a user. The field is required, so an empty
// body cannot clear the channel.
func parseChannelID(raw json.RawMessage) (pgtype.Int8, error) {
	if bytes.Equal(raw, []byte("null")) {
		return pgtype.Int8{}, nil
	}
	var id int64
	if len(raw) == 0 || json.Unmarshal(raw, &id) != nil || id >= 0 || id < -(1<<53-1) {
		return pgtype.Int8{}, invalid("channel_chat_id must be a channel's negative chat ID, or null to clear it")
	}
	return pgtype.Int8{Int64: id, Valid: true}, nil
}
