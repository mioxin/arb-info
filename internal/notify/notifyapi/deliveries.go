package notifyapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

// deliveryJSON is an entry of the delivery log. Payload is the alert's
// content as the notifier stored it; LastError is already sanitized there.
type deliveryJSON struct {
	DeliveryID     int64           `json:"delivery_id"`
	RuleID         string          `json:"rule_id"`
	RuleVersion    int32           `json:"rule_version"`
	Target         string          `json:"target"`
	State          string          `json:"state"`
	Attempts       int32           `json:"attempts"`
	Payload        json.RawMessage `json:"payload"`
	CalculatedAtMS int64           `json:"calculated_at_ms"`
	ExpiresAtMS    int64           `json:"expires_at_ms"`
	SentAt         *time.Time      `json:"sent_at"`
	LatencyMS      *int64          `json:"latency_ms"`
	LastError      *string         `json:"last_error"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// adminDeliveryJSON adds the recipient, null for a channel delivery, and
// Telegram's message ID.
type adminDeliveryJSON struct {
	deliveryJSON
	UserID            *string `json:"user_id"`
	Username          *string `json:"username"`
	TelegramMessageID *int64  `json:"telegram_message_id"`
}

type deliveriesJSON[T any] struct {
	Deliveries []T     `json:"deliveries"`
	Next       *string `json:"next"`
}

// listOwnDeliveries lists the alerts of the caller's personal rules,
// deleted rules included. Channel deliveries belong to no user.
func (a *API) listOwnDeliveries(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	after, limit, err := idPage(r)
	if err != nil {
		return err
	}
	var rows []notifyapidb.ListOwnDeliveriesRow
	if err := a.op(r, func(ctx context.Context) (err error) {
		rows, err = a.deliveries.ListOwnDeliveries(ctx, notifyapidb.ListOwnDeliveriesParams{
			UserID: p.UserID, AfterID: after, RowLimit: int32(limit + 1),
		})
		return err
	}); err != nil {
		return err
	}
	list, next := pageOf(rows, limit, ownDelivery,
		func(row notifyapidb.ListOwnDeliveriesRow) string { return strconv.FormatInt(row.DeliveryID, 10) })
	return writeJSON(w, http.StatusOK, deliveriesJSON[deliveryJSON]{list, next})
}

// listAllDeliveries lists every delivery for the admin.
func (a *API) listAllDeliveries(w http.ResponseWriter, r *http.Request, _ access.Principal) error {
	after, limit, err := idPage(r)
	if err != nil {
		return err
	}
	var rows []notifyapidb.ListAllDeliveriesRow
	if err := a.op(r, func(ctx context.Context) (err error) {
		rows, err = a.deliveries.ListAllDeliveries(ctx, notifyapidb.ListAllDeliveriesParams{AfterID: after, RowLimit: int32(limit + 1)})
		return err
	}); err != nil {
		return err
	}
	list, next := pageOf(rows, limit, adminDelivery,
		func(row notifyapidb.ListAllDeliveriesRow) string { return strconv.FormatInt(row.DeliveryID, 10) })
	return writeJSON(w, http.StatusOK, deliveriesJSON[adminDeliveryJSON]{list, next})
}

func ownDelivery(d notifyapidb.ListOwnDeliveriesRow) deliveryJSON {
	return deliveryJSON{
		DeliveryID: d.DeliveryID, RuleID: d.RuleID.String(), RuleVersion: d.RuleVersion, Target: d.Target,
		State: d.State, Attempts: d.Attempts, Payload: d.Payload,
		CalculatedAtMS: d.CalculatedAtMs, ExpiresAtMS: d.ExpiresAtMs,
		SentAt: timePtr(d.SentAt), LatencyMS: intPtr(d.LatencyMs), LastError: textPtr(d.LastError),
		CreatedAt: d.CreatedAt.Time, UpdatedAt: d.UpdatedAt.Time,
	}
}

func adminDelivery(d notifyapidb.ListAllDeliveriesRow) adminDeliveryJSON {
	return adminDeliveryJSON{
		deliveryJSON: ownDelivery(notifyapidb.ListOwnDeliveriesRow{
			DeliveryID: d.DeliveryID, RuleID: d.RuleID, RuleVersion: d.RuleVersion, Target: d.Target,
			State: d.State, Attempts: d.Attempts, Payload: d.Payload,
			CalculatedAtMs: d.CalculatedAtMs, ExpiresAtMs: d.ExpiresAtMs,
			SentAt: d.SentAt, LatencyMs: d.LatencyMs, LastError: d.LastError,
			CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
		}),
		UserID: uuidPtr(d.UserID), Username: textPtr(d.Username), TelegramMessageID: intPtr(d.TelegramMessageID),
	}
}

func uuidPtr(id pgtype.UUID) *string {
	if !id.Valid {
		return nil
	}
	s := id.String()
	return &s
}
