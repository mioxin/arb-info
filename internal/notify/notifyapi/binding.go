package notifyapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

// bindingTTL is the life of a binding link.
const bindingTTL = 10 * time.Minute

type bindingJSON struct {
	// State is none, active or blocked (the user blocked the bot).
	State            string     `json:"state"`
	TelegramUserID   *int64     `json:"telegram_user_id"`
	TelegramUsername *string    `json:"telegram_username"`
	BoundAt          *time.Time `json:"bound_at"`
}

func (a *API) getBinding(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	var row notifyapidb.GetBindingRow
	err := a.op(r, func(ctx context.Context) (err error) {
		row, err = a.q.GetBinding(ctx, p.UserID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return writeJSON(w, http.StatusOK, bindingJSON{State: "none"})
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, bindingJSON{
		State: row.State, TelegramUserID: &row.TelegramUserID,
		TelegramUsername: textPtr(row.TelegramUsername), BoundAt: timePtr(row.BoundAt),
	})
}

// issueBinding issues a one-time deep link. The token leaves the process
// only in this response; the database holds its SHA-256.
func (a *API) issueBinding(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	if !p.HasGrant(access.GrantBot) {
		return errForbidden
	}
	if a.BotUsername == "" {
		return refuse(http.StatusServiceUnavailable, "Telegram binding is not configured on this deployment")
	}
	if err := spend(a.BindingLimit, p); err != nil {
		return err
	}
	token, hash := access.NewSecret(access.BindingPrefix)
	var expires pgtype.Timestamptz
	err := a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) (err error) {
		expires, err = q.InsertBindingToken(ctx, notifyapidb.InsertBindingTokenParams{
			TokenHash: hash, UserID: p.UserID, TtlSeconds: int64(bindingTTL / time.Second),
		})
		if err != nil {
			return err
		}
		return audit(ctx, q, p.UserID, "telegram.bind_token", p.UserID.String(), map[string]any{"expires_at": expires.Time})
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, struct {
		Link      string    `json:"link"`
		ExpiresAt time.Time `json:"expires_at"`
	}{"https://t.me/" + a.BotUsername + "?start=" + token, expires.Time})
}

// unbind unlinks the caller's Telegram account. It needs no grant, so a
// user who lost one can still unlink.
func (a *API) unbind(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	return a.unlink(w, r, p, p.UserID)
}

// unbindUser unlinks any user's account for the admin. A disabled user
// cannot do it, and until it is done nobody else can bind that account.
func (a *API) unbindUser(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	user, err := pathID(r)
	if err != nil {
		return err
	}
	return a.unlink(w, r, p, user)
}

// unlink ends the user's unused binding links and the binding; having
// neither is 404. The notifier then revokes unsent alerts and removes the
// account from the channel. No limit applies: whoever uses up the user's
// changes must not keep the account linked.
func (a *API) unlink(w http.ResponseWriter, r *http.Request, p access.Principal, user pgtype.UUID) error {
	err := a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) error {
		links, err := q.DeleteUnusedBindingTokens(ctx, user)
		if err != nil {
			return err
		}
		detail := map[string]any{"links_ended": links}
		account, err := q.RevokeBinding(ctx, user)
		switch {
		case err == nil:
			detail["telegram_user_id"] = account
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		case links == 0:
			return errNotFound
		}
		return audit(ctx, q, p.UserID, "telegram.unbind", user.String(), detail)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
