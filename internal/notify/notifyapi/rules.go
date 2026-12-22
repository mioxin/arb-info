package notifyapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/notify/notifyapidb"
)

// maxRules is the number of personal rules a user may keep.
const maxRules = 20

// ruleScope selects whose rules a request works on. The queries match both
// fields, so no scope reaches a rule of another.
type ruleScope struct {
	target string
	owner  pgtype.UUID // NULL for shared rules
	audit  string      // action prefix
}

// personalRules is the caller's own rules, delivered by the bot.
func personalRules(p access.Principal) ruleScope {
	return ruleScope{target: "bot", owner: p.UserID, audit: "rule."}
}

// sharedRules is the ownerless rules, delivered to the channel. Only admin
// routes use it.
func sharedRules(access.Principal) ruleScope {
	return ruleScope{target: "channel", audit: "rule.shared."}
}

type ruleJSON struct {
	RuleID         string    `json:"rule_id"`
	RuleVersion    int32     `json:"rule_version"`
	PresetVersion  string    `json:"preset_version"`
	RequestedQuote string    `json:"requested_quote"`
	Assets         []string  `json:"assets"`
	Venues         []string  `json:"venues"`
	Metric         string    `json:"metric"`
	Threshold      string    `json:"threshold"`
	RearmBelow     *string   `json:"rearm_below"`
	MinIntervalS   int32     `json:"min_interval_s"`
	Enabled        bool      `json:"enabled"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// Valid is false with a Reason when the rule can no longer match.
	Valid  bool    `json:"valid"`
	Reason *string `json:"reason"`
}

// ruleRow is the stored rule; every query that returns one selects the
// same columns.
type ruleRow = notifyapidb.ListOwnRulesRow

func (a *API) ruleJSON(row ruleRow) ruleJSON {
	out := ruleJSON{
		RuleID: row.RuleID.String(), RuleVersion: row.RuleVersion,
		PresetVersion: row.PresetVersion, RequestedQuote: row.RequestedQuote,
		Assets: row.Assets, Venues: row.Venues, Metric: row.Metric, Threshold: row.Threshold,
		MinIntervalS: row.MinIntervalS, Enabled: row.Enabled,
		CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, Valid: true,
	}
	if row.RearmBelow != "" {
		out.RearmBelow = &row.RearmBelow
	}
	if _, err := a.Topology.Resolve(row.PresetVersion, row.RequestedQuote); err != nil {
		reason := "preset retired"
		out.Valid, out.Reason = false, &reason
	}
	return out
}

type rulesJSON struct {
	Rules []ruleJSON `json:"rules"`
	Next  *string    `json:"next"`
}

// listOwnRules lists the caller's rules in one page: the cap bounds them.
func (a *API) listOwnRules(w http.ResponseWriter, r *http.Request, p access.Principal) error {
	var rows []ruleRow
	err := a.op(r, func(ctx context.Context) (err error) {
		rows, err = a.q.ListOwnRules(ctx, p.UserID)
		return err
	})
	if err != nil {
		return err
	}
	out := rulesJSON{Rules: make([]ruleJSON, 0, len(rows))}
	for _, row := range rows {
		out.Rules = append(out.Rules, a.ruleJSON(row))
	}
	return writeJSON(w, http.StatusOK, out)
}

func (a *API) listSharedRules(w http.ResponseWriter, r *http.Request, _ access.Principal) error {
	limit, token, err := pageParams(r.URL.Query())
	if err != nil {
		return err
	}
	params := notifyapidb.ListSharedRulesParams{RowLimit: int32(limit + 1)}
	if token != "" {
		if params.AfterAt, params.AfterID, err = parseRuleToken(token); err != nil {
			return err
		}
	}
	var rows []notifyapidb.ListSharedRulesRow
	if err := a.op(r, func(ctx context.Context) (err error) {
		rows, err = a.q.ListSharedRules(ctx, params)
		return err
	}); err != nil {
		return err
	}
	list, next := pageOf(rows, limit,
		func(row notifyapidb.ListSharedRulesRow) ruleJSON { return a.ruleJSON(ruleRow(row)) },
		func(row notifyapidb.ListSharedRulesRow) string { return ruleToken(row.CreatedAt, row.RuleID) })
	return writeJSON(w, http.StatusOK, rulesJSON{Rules: list, Next: next})
}

// ruleToken is the position of a rule in (created_at, rule_id) order; the
// microseconds are PostgreSQL's full precision.
func ruleToken(at pgtype.Timestamptz, id pgtype.UUID) string {
	return fmt.Sprintf("%d.%s", at.Time.UnixMicro(), id.String())
}

// parseRuleToken accepts exactly the tokens ruleToken produces.
func parseRuleToken(token string) (at pgtype.Timestamptz, id pgtype.UUID, err error) {
	micros, rest, _ := strings.Cut(token, ".")
	n, err := strconv.ParseInt(micros, 10, 64)
	if err != nil || n < 1 || n > 1<<53 || id.Scan(rest) != nil {
		return at, id, errPageToken
	}
	at = pgtype.Timestamptz{Time: time.UnixMicro(n), Valid: true}
	if ruleToken(at, id) != token {
		return at, id, errPageToken
	}
	return at, id, nil
}

// createRule adds a rule. A personal rule needs the bot grant and room
// under the cap.
func (a *API) createRule(scopeOf func(access.Principal) ruleScope) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p access.Principal) error {
		scope := scopeOf(p)
		values, err := a.ruleRequest(w, r, p, scope)
		if err != nil {
			return err
		}
		var row notifyapidb.InsertRuleRow
		err = a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) (err error) {
			if scope.owner.Valid {
				if err := underRuleCap(ctx, q, scope.owner); err != nil {
					return err
				}
			}
			row, err = q.InsertRule(ctx, notifyapidb.InsertRuleParams{
				OwnerUserID: scope.owner, Target: scope.target,
				PresetVersion: values.preset, RequestedQuote: values.quote, Assets: values.assets, Venues: values.venues,
				Metric: values.metric, Threshold: values.threshold, RearmBelow: values.rearmBelow,
				MinIntervalS: values.minInterval, Enabled: values.enabled,
			})
			if err != nil {
				return err
			}
			return audit(ctx, q, p.UserID, scope.audit+"create", row.RuleID.String(), values.audited())
		})
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusCreated, a.ruleJSON(ruleRow(row)))
	}
}

// underRuleCap locks the user, so concurrent creations count each other.
func underRuleCap(ctx context.Context, q *notifyapidb.Queries, user pgtype.UUID) error {
	if _, err := q.LockRuleOwner(ctx, user); err != nil {
		return err
	}
	n, err := q.CountOwnRules(ctx, user)
	if err != nil {
		return err
	}
	if n >= maxRules {
		return refuse(http.StatusConflict, fmt.Sprintf("rule limit reached: at most %d rules per user", maxRules))
	}
	return nil
}

// updateRule replaces a rule's parameters under a new version. Like a
// creation it needs the bot grant for a personal rule.
func (a *API) updateRule(scopeOf func(access.Principal) ruleScope) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p access.Principal) error {
		scope := scopeOf(p)
		id, err := pathID(r)
		if err != nil {
			return err
		}
		values, err := a.ruleRequest(w, r, p, scope)
		if err != nil {
			return err
		}
		var row notifyapidb.UpdateRuleRow
		err = a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) (err error) {
			row, err = q.UpdateRule(ctx, notifyapidb.UpdateRuleParams{
				RuleID: id, OwnerUserID: scope.owner, Target: scope.target,
				PresetVersion: values.preset, RequestedQuote: values.quote, Assets: values.assets, Venues: values.venues,
				Metric: values.metric, Threshold: values.threshold, RearmBelow: values.rearmBelow,
				MinIntervalS: values.minInterval, Enabled: values.enabled,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound
			}
			if err != nil {
				return err
			}
			detail := values.audited()
			detail["rule_version"] = row.RuleVersion
			return audit(ctx, q, p.UserID, scope.audit+"update", id.String(), detail)
		})
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, a.ruleJSON(ruleRow(row)))
	}
}

// deleteRule soft-deletes a rule; its deliveries stay readable. It needs
// no grant, so a user who lost bot can still clean up.
func (a *API) deleteRule(scopeOf func(access.Principal) ruleScope) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p access.Principal) error {
		scope := scopeOf(p)
		id, err := pathID(r)
		if err != nil {
			return err
		}
		if err := spend(a.ChangeLimit, p); err != nil {
			return err
		}
		err = a.tx(r, func(ctx context.Context, q *notifyapidb.Queries) error {
			n, err := q.DeleteRule(ctx, notifyapidb.DeleteRuleParams{RuleID: id, Target: scope.target, OwnerUserID: scope.owner})
			if err != nil {
				return err
			}
			if n == 0 {
				return errNotFound
			}
			return audit(ctx, q, p.UserID, scope.audit+"delete", id.String(), map[string]any{})
		})
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// ruleRequest checks the grant, reads and validates the body and spends
// the caller's change limit.
func (a *API) ruleRequest(w http.ResponseWriter, r *http.Request, p access.Principal, scope ruleScope) (ruleValues, error) {
	if scope.owner.Valid && !p.HasGrant(access.GrantBot) {
		return ruleValues{}, errForbidden
	}
	var in ruleInput
	if err := decode(w, r, &in); err != nil {
		return ruleValues{}, err
	}
	values, err := a.validate(in)
	if err != nil {
		return ruleValues{}, err
	}
	return values, spend(a.ChangeLimit, p)
}
