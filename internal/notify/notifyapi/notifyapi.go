// Package notifyapi serves the notify endpoints of the API process: the
// Telegram binding, alert rules, the delivery log, channel access and
// their admin side (docs/contracts/v1/README.md, "Notifier"). It works on
// PostgreSQL alone, as arb_api: it never holds the bot token and never
// calls Telegram. The notifier acts on what is stored here and re-checks
// grants, bindings and rules before every effect.
package notifyapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
	"github.com/mioxin/arb-info/internal/topology"
)

// opTimeout bounds the database work of one request, transactions
// included, like the access service's.
const opTimeout = 2 * time.Second

// Config wires the notify endpoints.
type Config struct {
	Pool *pgxpool.Pool
	// DeliveryReads serves the delivery lists. A user with a long log makes
	// them slow, so they must not share the pool that checks credentials.
	DeliveryReads *pgxpool.Pool
	Topology      topology.Config
	// BotUsername (TELEGRAM_BOT_USERNAME, without @) is the bot that
	// binding links open. Without it no binding link is issued; everything
	// else works.
	BotUsername string
	// BindingLimit limits binding links per user, default 5 and then one
	// more every 2 minutes; ChangeLimit limits changes of rules and channel
	// requests per user, default 10 and then one more every 6 s. Both are per
	// replica.
	BindingLimit *access.Limiter
	ChangeLimit  *access.Limiter
	Logger       *slog.Logger
}

// API is the notify surface of one API replica.
type API struct {
	Config
	q          *notifyapidb.Queries
	deliveries *notifyapidb.Queries // on DeliveryReads
	// assets and venues are the ones a rule may name: the identities the
	// engine publishes in signals.
	assets, venues []string
}

// A Telegram username: 5 to 32 letters, digits and underscores, starting
// with a letter.
var botUsername = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{4,31}$`)

// New validates the configuration.
func New(cfg Config) (*API, error) {
	if cfg.BotUsername != "" && !botUsername.MatchString(cfg.BotUsername) {
		return nil, errors.New("notifyapi: TELEGRAM_BOT_USERNAME must be the bot's username without @")
	}
	if cfg.BindingLimit == nil {
		cfg.BindingLimit = access.NewLimiter(2*time.Minute, 5)
	}
	if cfg.ChangeLimit == nil {
		cfg.ChangeLimit = access.NewLimiter(6*time.Second, 10)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	a := &API{Config: cfg, q: notifyapidb.New(cfg.Pool), deliveries: notifyapidb.New(cfg.DeliveryReads)}
	for _, asset := range cfg.Topology.Assets {
		for _, venue := range asset.Venues {
			a.venues = append(a.venues, venue)
			a.assets = append(a.assets, asset.Markets[venue].BaseAssetID)
		}
	}
	a.assets, a.venues = sortedSet(a.assets), sortedSet(a.venues)
	return a, nil
}

// Routes are the notify endpoints behind the access checks. Rules and the
// caller's delivery log are open to a key with the settings scope;
// everything that concerns a Telegram identity needs a web session.
func (a *API) Routes() []access.Route {
	settings := access.AuthAny(access.ScopeSettings)
	route := func(pattern string, auth access.Auth, h handlerFunc) access.Route {
		return access.Route{Pattern: pattern, Auth: auth, Handler: a.handle(h)}
	}
	exempt := func(rt access.Route) access.Route {
		rt.Exempt = true
		return rt
	}
	return []access.Route{
		// The page offers to unlink only what this has shown.
		exempt(route("GET /v1/telegram/binding", access.AuthSession, a.getBinding)),
		route("POST /v1/telegram/binding", access.AuthSession, a.issueBinding),
		exempt(route("DELETE /v1/telegram/binding", access.AuthSession, a.unbind)),
		route("GET /v1/telegram/channel/join", access.AuthSession, a.getMembership),
		route("POST /v1/telegram/channel/join", access.AuthSession, a.joinChannel),

		route("GET /v1/rules", settings, a.listOwnRules),
		route("POST /v1/rules", settings, a.createRule(personalRules)),
		route("PUT /v1/rules/{id}", settings, a.updateRule(personalRules)),
		route("DELETE /v1/rules/{id}", settings, a.deleteRule(personalRules)),
		route("GET /v1/deliveries", settings, a.listOwnDeliveries),

		route("GET /v1/admin/rules", access.AuthAdmin, a.listSharedRules),
		route("POST /v1/admin/rules", access.AuthAdmin, a.createRule(sharedRules)),
		route("PUT /v1/admin/rules/{id}", access.AuthAdmin, a.updateRule(sharedRules)),
		route("DELETE /v1/admin/rules/{id}", access.AuthAdmin, a.deleteRule(sharedRules)),
		route("GET /v1/admin/telegram/channel", access.AuthAdmin, a.getChannel),
		route("PUT /v1/admin/telegram/channel", access.AuthAdmin, a.putChannel),
		route("GET /v1/admin/telegram/members", access.AuthAdmin, a.listMembers),
		route("GET /v1/admin/deliveries", access.AuthAdmin, a.listAllDeliveries),
		exempt(route("DELETE /v1/admin/users/{id}/telegram", access.AuthAdmin, a.unbindUser)),
	}
}

// op runs database work under the operation timeout.
func (a *API) op(r *http.Request, fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(r.Context(), opTimeout)
	defer cancel()
	return fn(ctx)
}

// tx runs fn in one transaction under the operation timeout.
func (a *API) tx(r *http.Request, fn func(ctx context.Context, q *notifyapidb.Queries) error) error {
	return a.op(r, func(ctx context.Context) error {
		return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error { return fn(ctx, a.q.WithTx(tx)) })
	})
}

// audit records a change in the transaction that makes it. detail never
// holds a binding token or an invite link.
func audit(ctx context.Context, q *notifyapidb.Queries, actor pgtype.UUID, action, target string, detail map[string]any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return q.InsertAudit(ctx, notifyapidb.InsertAuditParams{ActorUserID: actor, Action: action, Target: target, Detail: raw})
}

// sortedSet returns the distinct values in order, never nil: the array
// columns are NOT NULL.
func sortedSet(values []string) []string {
	out := append([]string{}, values...)
	slices.Sort(out)
	return slices.Compact(out)
}
