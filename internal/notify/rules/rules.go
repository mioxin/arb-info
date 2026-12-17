// Package rules is the notifier's threshold evaluator: which upserts a rule
// watches, and the per-(rule, episode) transition that decides when an
// alert fires (docs/contracts/v1/README.md, "Notifier"). It reads the
// engine's own result strings for the rule's view and never recalculates
// them, so an alert shows exactly what the API serves for that view.
package rules

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cockroachdb/apd/v3"
)

// Metric names the engine result a rule compares with its threshold.
type Metric string

const (
	// MetricNetProfit reads the signal's net_profit_quote.
	MetricNetProfit Metric = "net_profit_quote"
	// MetricReturnPct reads the signal's return_on_purchase_cost_pct.
	MetricReturnPct Metric = "return_pct"
)

// Rule is one enabled alert rule at one version.
type Rule struct {
	ID      [16]byte
	Version int32
	// PresetVersion and RequestedQuote are the topology view the rule
	// watches, in the canonical form the engine publishes.
	PresetVersion  string
	RequestedQuote string
	// Assets and Venues restrict the route; empty means all. A route
	// matches Venues when both its buy and its sell venue are listed.
	Assets []string
	Venues []string
	Metric Metric
	// Threshold arms the rule; RearmBelow (at most Threshold) re-arms it.
	Threshold  apd.Decimal
	RearmBelow apd.Decimal
	// MinInterval is the shortest time between two attempted alerts of the
	// rule on one route.
	MinInterval time.Duration
}

// NewRule validates the rule's decimals and metric.
func NewRule(id [16]byte, version int32, preset, quote string, assets, venues []string, metric, threshold, rearmBelow string, minInterval time.Duration) (Rule, error) {
	r := Rule{
		ID: id, Version: version, PresetVersion: preset, RequestedQuote: quote,
		Assets: assets, Venues: venues, Metric: Metric(metric), MinInterval: minInterval,
	}
	if r.Metric != MetricNetProfit && r.Metric != MetricReturnPct {
		return Rule{}, fmt.Errorf("rules: unknown metric %q", metric)
	}
	if _, _, err := r.Threshold.SetString(threshold); err != nil {
		return Rule{}, fmt.Errorf("rules: threshold: %w", err)
	}
	if _, _, err := r.RearmBelow.SetString(rearmBelow); err != nil {
		return Rule{}, fmt.Errorf("rules: rearm level: %w", err)
	}
	if r.RearmBelow.Cmp(&r.Threshold) > 0 {
		return Rule{}, errors.New("rules: rearm level above the threshold")
	}
	return r, nil
}

// Signal holds the upsert fields a rule reads.
type Signal struct {
	PresetVersion  string
	RequestedQuote string
	AssetID        string
	BuyVenue       string
	SellVenue      string
	NetProfitQuote string
	ReturnPct      string
}

// RouteKey identifies a route for min_interval: asset, buy and sell venue.
func (s Signal) RouteKey() string { return s.AssetID + "|" + s.BuyVenue + "|" + s.SellVenue }

// Matches reports whether the rule watches the signal's view and route.
func (r Rule) Matches(s Signal) bool {
	return s.PresetVersion == r.PresetVersion && s.RequestedQuote == r.RequestedQuote &&
		(len(r.Assets) == 0 || slices.Contains(r.Assets, s.AssetID)) &&
		(len(r.Venues) == 0 || slices.Contains(r.Venues, s.BuyVenue) && slices.Contains(r.Venues, s.SellVenue))
}

// value is the metric's engine result.
func (r Rule) value(s Signal) (*apd.Decimal, error) {
	raw := s.NetProfitQuote
	if r.Metric == MetricReturnPct {
		raw = s.ReturnPct
	}
	d, _, err := apd.NewFromString(raw)
	if err != nil {
		return nil, fmt.Errorf("rules: %s %q: %w", r.Metric, raw, err)
	}
	return d, nil
}

// State is the stored threshold state of one rule on one episode.
type State struct {
	RuleVersion  int32
	RouteKey     string
	Partition    string
	OwnerEpoch   int64
	LastRevision int64
	Above        bool
	Closed       bool
}

// Step is the outcome of one upsert for one rule.
type Step struct {
	// State is the state after the upsert; Write reports that it changed
	// and must be stored.
	State State
	Write bool
	// Arm reports a threshold crossing: an alert, unless an attempted
	// alert of the rule and route lies within MinInterval. A suppressed
	// crossing is consumed all the same (State.Above stays true).
	Arm bool
	// Rearm reports that the value fell below the re-arm level: the
	// episode's unsent alerts of this rule are superseded.
	Rearm bool
	// Refresh reports that the episode stays armed: its unsent alert takes
	// the upsert's content and validity.
	Refresh bool
	// Guarded reports an upsert the episode has already seen (a replay),
	// under any rule version; nothing changes.
	Guarded bool
}

// Upsert applies one upsert of an episode, at revision, to the rule's
// state. prev is the stored state, if any. Writes happen only on a change,
// which makes LastRevision a sound replay guard: an event at or below it
// is either the change itself or older than it, and every later event
// re-evaluates to no change. Episode revisions and the closed flag are
// facts of the stream, not of the rule, so both apply whatever rule
// version wrote the state; a state of another rule version only loses its
// threshold position, so an edited rule evaluates afresh. The rule must
// match s.
func (r Rule) Upsert(prev *State, s Signal, revision int64, partition string, epoch int64) (Step, error) {
	switch {
	case prev == nil:
		prev = &State{RuleVersion: r.Version, RouteKey: s.RouteKey(), Partition: partition, OwnerEpoch: epoch}
	case revision <= prev.LastRevision:
		return Step{State: *prev, Guarded: true}, nil
	case prev.Closed:
		return Step{State: *prev}, nil
	case prev.RuleVersion != r.Version:
		prev = &State{RuleVersion: r.Version, RouteKey: s.RouteKey(), Partition: prev.Partition,
			OwnerEpoch: prev.OwnerEpoch, LastRevision: prev.LastRevision}
	}
	v, err := r.value(s)
	if err != nil {
		return Step{}, err
	}
	next := *prev
	switch {
	case !prev.Above && v.Cmp(&r.Threshold) >= 0:
		next.Above, next.LastRevision = true, revision
		return Step{State: next, Write: true, Arm: true}, nil
	case prev.Above && v.Cmp(&r.RearmBelow) < 0:
		next.Above, next.LastRevision = false, revision
		return Step{State: next, Write: true, Rearm: true}, nil
	case prev.Above:
		return Step{State: next, Refresh: true}, nil
	}
	return Step{State: next}, nil
}

// MinRemaining is the least validity a delivery must have left when it is
// claimed and again before the call: a quarter of the signal's max age,
// at most one second.
func MinRemaining(maxAgeMS int64) int64 { return min(1000, max(maxAgeMS, 0)/4) }
