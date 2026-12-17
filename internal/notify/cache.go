package notify

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/notify/rules"
)

// cacheReload is the rule cache's full-reload interval.
const cacheReload = 2 * time.Second

// rule is an eligible rule with its delivery target.
type rule struct {
	rules.Rule
	Target string
	Owner  pgtype.UUID
}

// ruleCache holds the rules that may alert, indexed by view. It only
// decides whether the consumer inserts a delivery; the claim re-checks
// everything, so a reload interval of staleness is harmless. Every reload
// reads the whole set, so deletes, grant and binding changes are all seen
// without change tracking.
type ruleCache struct {
	q      *notifydb.Queries
	byView atomic.Pointer[map[string][]rule]
	logger *slog.Logger
}

func newRuleCache(q *notifydb.Queries, logger *slog.Logger) *ruleCache {
	c := &ruleCache{q: q, logger: logger}
	c.byView.Store(&map[string][]rule{})
	return c
}

// load replaces the cache with the eligible rules. A rule that fails
// validation is skipped and logged, never fatal: rules are user data.
func (c *ruleCache) load(ctx context.Context) error {
	rows, err := c.q.EligibleRules(ctx)
	if err != nil {
		return err
	}
	byView := make(map[string][]rule)
	for _, row := range rows {
		r, err := rules.NewRule(row.RuleID.Bytes, row.RuleVersion, row.PresetVersion, row.RequestedQuote,
			row.Assets, row.Venues, row.Metric, row.Threshold, row.RearmBelow,
			time.Duration(row.MinIntervalS)*time.Second)
		if err != nil {
			c.logger.Warn("notify rule skipped", "rule_id", row.RuleID, "error", err)
			continue
		}
		key := viewKey(r.PresetVersion, r.RequestedQuote)
		byView[key] = append(byView[key], rule{Rule: r, Target: row.Target, Owner: row.OwnerUserID})
	}
	c.byView.Store(&byView)
	return nil
}

// run reloads the cache until ctx ends. A failed reload keeps the
// previous set.
func (c *ruleCache) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := c.load(ctx); err != nil && ctx.Err() == nil {
			c.logger.Warn("notify rule reload failed; keeping the previous rules", "error", err)
		}
	}
}

// match returns the rules that watch the signal.
func (c *ruleCache) match(s rules.Signal) []rule {
	var out []rule
	for _, r := range (*c.byView.Load())[viewKey(s.PresetVersion, s.RequestedQuote)] {
		if r.Matches(s) {
			out = append(out, r)
		}
	}
	return out
}

func viewKey(preset, quote string) string { return preset + "|" + quote }
