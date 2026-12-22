package notifyapi

import (
	"regexp"
	"slices"

	"github.com/cockroachdb/apd/v3"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/notify/rules"
)

// Bounds of a rule's parameters; the table checks the interval too.
const (
	defaultInterval = 600
	minInterval     = 60
	maxInterval     = 86400
	// maxViewLength bounds the view parameters before they are parsed.
	maxViewLength = 128
)

// ruleInput is the body of a rule's creation or edit. An edit replaces the
// whole rule: an omitted optional field takes its default.
type ruleInput struct {
	PresetVersion  string   `json:"preset_version"`
	RequestedQuote string   `json:"requested_quote"`
	Assets         []string `json:"assets"`
	Venues         []string `json:"venues"`
	Metric         string   `json:"metric"`
	Threshold      string   `json:"threshold"`
	RearmBelow     *string  `json:"rearm_below"`
	MinIntervalS   *int32   `json:"min_interval_s"`
	Enabled        *bool    `json:"enabled"`
}

// ruleValues is a validated rule in its stored form.
type ruleValues struct {
	preset, quote  string
	assets, venues []string
	metric         string
	threshold      string
	rearmBelow     pgtype.Text
	minInterval    int32
	enabled        bool
}

// validate resolves the view and normalizes the rule.
func (a *API) validate(in ruleInput) (ruleValues, error) {
	// Resolve reads an empty parameter as the default view's; a rule names
	// its view.
	if in.PresetVersion == "" || in.RequestedQuote == "" {
		return ruleValues{}, invalid("preset_version and requested_quote are required")
	}
	if len(in.PresetVersion) > maxViewLength || len(in.RequestedQuote) > maxViewLength {
		return ruleValues{}, invalid("unknown preset or size")
	}
	view, err := a.Topology.Resolve(in.PresetVersion, in.RequestedQuote)
	if err != nil {
		return ruleValues{}, invalid("unknown preset or size")
	}
	v := ruleValues{
		preset: view.PresetVersion, quote: view.RequestedQuote, metric: in.Metric,
		assets: sortedSet(in.Assets), venues: sortedSet(in.Venues),
		minInterval: defaultInterval, enabled: true,
	}
	if !subset(v.assets, a.assets) {
		return ruleValues{}, invalid("assets contains an unknown asset")
	}
	if !subset(v.venues, a.venues) {
		return ruleValues{}, invalid("venues contains an unknown venue")
	}
	// A route matches when both its venues are listed.
	if len(v.venues) == 1 {
		return ruleValues{}, invalid("venues needs at least two venues, or none for all")
	}
	if m := rules.Metric(in.Metric); m != rules.MetricNetProfit && m != rules.MetricReturnPct {
		return ruleValues{}, invalid("metric must be net_profit_quote or return_pct")
	}
	threshold, ok := decimal(in.Threshold)
	if !ok {
		return ruleValues{}, invalid("threshold must be a decimal string with at most 18 integer and 8 fractional digits")
	}
	v.threshold = threshold.Text('f')
	if in.RearmBelow != nil {
		rearm, ok := decimal(*in.RearmBelow)
		if !ok {
			return ruleValues{}, invalid("rearm_below must be a decimal string with at most 18 integer and 8 fractional digits")
		}
		if rearm.Cmp(threshold) > 0 {
			return ruleValues{}, invalid("rearm_below must not exceed threshold")
		}
		v.rearmBelow = pgtype.Text{String: rearm.Text('f'), Valid: true}
	}
	if in.MinIntervalS != nil {
		v.minInterval = *in.MinIntervalS
	}
	if v.minInterval < minInterval || v.minInterval > maxInterval {
		return ruleValues{}, invalid("min_interval_s must be from 60 to 86400")
	}
	if in.Enabled != nil {
		v.enabled = *in.Enabled
	}
	return v, nil
}

// audited is the rule as the audit records it.
func (v ruleValues) audited() map[string]any {
	d := map[string]any{
		"preset_version": v.preset, "requested_quote": v.quote, "assets": v.assets, "venues": v.venues,
		"metric": v.metric, "threshold": v.threshold, "min_interval_s": v.minInterval, "enabled": v.enabled,
	}
	if v.rearmBelow.Valid {
		d["rearm_below"] = v.rearmBelow.String
	}
	return d
}

// subset reports whether every value is known; known is sorted.
func subset(values, known []string) bool {
	for _, v := range values {
		if _, ok := slices.BinarySearch(known, v); !ok {
			return false
		}
	}
	return true
}

// The wire decimal with an optional minus sign: no exponent, NaN or
// infinity, and bounded digits.
var decimalForm = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,17})([.][0-9]{1,8})?$`)

// decimal parses a bounded decimal without trailing fractional zeros or a
// negative zero.
func decimal(s string) (*apd.Decimal, bool) {
	if !decimalForm.MatchString(s) {
		return nil, false
	}
	d, _, err := apd.NewFromString(s)
	if err != nil {
		return nil, false
	}
	d.Reduce(d)
	if d.IsZero() {
		d.Negative = false
	}
	return d, true
}
