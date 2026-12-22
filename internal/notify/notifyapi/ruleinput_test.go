package notifyapi

import (
	"slices"
	"strings"
	"testing"
)

func TestValidateRule(t *testing.T) {
	a, err := New(Config{Topology: demoTopology(t)})
	if err != nil {
		t.Fatal(err)
	}
	ptr := func(s string) *string { return &s }
	interval := func(n int32) *int32 { return &n }
	for _, tt := range []struct {
		name  string
		edit  func(*ruleInput)
		check func(ruleValues) bool // nil: refused
	}{
		{"defaults", func(*ruleInput) {}, func(v ruleValues) bool {
			return v.minInterval == 600 && v.enabled && !v.rearmBelow.Valid && v.assets != nil && v.venues != nil && v.threshold == "1.5"
		}},
		{"canonical size", func(in *ruleInput) { in.RequestedQuote = "100.0" }, func(v ruleValues) bool { return v.quote == "100" }},
		{"no preset", func(in *ruleInput) { in.PresetVersion = "" }, nil},
		{"no size", func(in *ruleInput) { in.RequestedQuote = "" }, nil},
		{"unknown preset", func(in *ruleInput) { in.PresetVersion = "nope" }, nil},
		{"size of another preset", func(in *ruleInput) { in.RequestedQuote = "500" }, nil},
		{"long size", func(in *ruleInput) { in.RequestedQuote = "1" + strings.Repeat("0", 5000) }, nil},

		{"filters are sets", func(in *ruleInput) {
			in.Assets, in.Venues = []string{"synthetic:BTC", "synthetic:BTC"}, []string{"bybit", "binance", "bybit"}
		}, func(v ruleValues) bool {
			return slices.Equal(v.assets, []string{"synthetic:BTC"}) && slices.Equal(v.venues, []string{"binance", "bybit"})
		}},
		{"unknown asset", func(in *ruleInput) { in.Assets = []string{"synthetic:ETH"} }, nil},
		{"unknown venue", func(in *ruleInput) { in.Venues = []string{"binance", "okx"} }, nil},
		{"one venue matches no route", func(in *ruleInput) { in.Venues = []string{"binance", "binance"} }, nil},

		{"return metric", func(in *ruleInput) { in.Metric = "return_pct" }, func(v ruleValues) bool { return v.metric == "return_pct" }},
		{"unknown metric", func(in *ruleInput) { in.Metric = "gross" }, nil},

		{"canonical threshold", func(in *ruleInput) { in.Threshold = "100.50000000" }, func(v ruleValues) bool { return v.threshold == "100.5" }},
		{"whole tens", func(in *ruleInput) { in.Threshold = "1000" }, func(v ruleValues) bool { return v.threshold == "1000" }},
		{"negative", func(in *ruleInput) { in.Threshold = "-0.25" }, func(v ruleValues) bool { return v.threshold == "-0.25" }},
		{"negative zero", func(in *ruleInput) { in.Threshold = "-0.0" }, func(v ruleValues) bool { return v.threshold == "0" }},
		{"largest", func(in *ruleInput) { in.Threshold = strings.Repeat("9", 18) + ".99999999" }, func(v ruleValues) bool { return len(v.threshold) == 27 }},
		{"19 digits", func(in *ruleInput) { in.Threshold = strings.Repeat("9", 19) }, nil},
		{"9 decimals", func(in *ruleInput) { in.Threshold = "0.123456789" }, nil},
		{"NaN", func(in *ruleInput) { in.Threshold = "NaN" }, nil},
		{"infinity", func(in *ruleInput) { in.Threshold = "Infinity" }, nil},
		{"exponent", func(in *ruleInput) { in.Threshold = "1e3" }, nil},
		{"plus sign", func(in *ruleInput) { in.Threshold = "+1" }, nil},
		{"leading zero", func(in *ruleInput) { in.Threshold = "01" }, nil},
		{"space", func(in *ruleInput) { in.Threshold = " 1" }, nil},
		{"newline", func(in *ruleInput) { in.Threshold = "1\n" }, nil},
		{"empty", func(in *ruleInput) { in.Threshold = "" }, nil},

		{"rearm below", func(in *ruleInput) { in.RearmBelow = ptr("1.20") }, func(v ruleValues) bool { return v.rearmBelow.String == "1.2" }},
		{"rearm at the threshold", func(in *ruleInput) { in.RearmBelow = ptr("1.50") }, func(v ruleValues) bool { return v.rearmBelow.Valid }},
		{"rearm above", func(in *ruleInput) { in.RearmBelow = ptr("1.51") }, nil},
		// Compared as numbers, not as text.
		{"rearm 9 under 10", func(in *ruleInput) { in.Threshold, in.RearmBelow = "10", ptr("9") }, func(v ruleValues) bool { return v.rearmBelow.String == "9" }},
		{"rearm malformed", func(in *ruleInput) { in.RearmBelow = ptr("") }, nil},

		{"shortest interval", func(in *ruleInput) { in.MinIntervalS = interval(60) }, func(v ruleValues) bool { return v.minInterval == 60 }},
		{"longest interval", func(in *ruleInput) { in.MinIntervalS = interval(86400) }, func(v ruleValues) bool { return v.minInterval == 86400 }},
		{"interval too short", func(in *ruleInput) { in.MinIntervalS = interval(59) }, nil},
		{"interval too long", func(in *ruleInput) { in.MinIntervalS = interval(86401) }, nil},
		{"disabled", func(in *ruleInput) { in.Enabled = new(bool) }, func(v ruleValues) bool { return !v.enabled }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := ruleInput{PresetVersion: "demo-preset-1", RequestedQuote: "100", Metric: "net_profit_quote", Threshold: "1.5"}
			tt.edit(&in)
			v, err := a.validate(in)
			if tt.check == nil {
				if err == nil {
					t.Fatalf("accepted as %+v", v)
				}
				return
			}
			if err != nil || !tt.check(v) {
				t.Fatalf("%+v, %v", v, err)
			}
		})
	}
}
