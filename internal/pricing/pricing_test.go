package pricing

import (
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/cockroachdb/apd/v3"
)

func goldenRoute() Route {
	return Route{
		Strategy: StrategyPrefunded,
		Scenario: ScenarioTakerTaker,
		Buy: Leg{
			Venue: "sim-a", Instrument: "BTC/USDT",
			BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
			BookEpoch: "book-a-1", BookVersion: 7,
			SourceTimeMS: 1780000000000, ReceivedAtMS: 1780000000010,
			PriceTick: "0.01", QuantityStep: "0.01",
			MinQuantity: "0.01", MinNotional: "1",
			Levels: []Level{{Price: "100", Quantity: "1"}, {Price: "101", Quantity: "1"}},
		},
		Sell: Leg{
			Venue: "sim-b", Instrument: "BTC/USDT",
			BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
			BookEpoch: "book-b-1", BookVersion: 3,
			SourceTimeMS: 1780000000020, ReceivedAtMS: 1780000000030,
			PriceTick: "0.01", QuantityStep: "0.01",
			MinQuantity: "0.01", MinNotional: "1",
			Levels: []Level{{Price: "102", Quantity: "2"}},
		},
		BuyFee:  Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: SettlementQuote},
		SellFee: Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: SettlementQuote},
	}
}

func TestGoldenBuy1Sell1(t *testing.T) {
	res, err := Execute(Request{
		PresetVersion: "demo-preset-1",
		Route:         goldenRoute(), RequestedQuote: "100.10",
		ExecutionBufferQuote: "0", RebalancingQuote: "0",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	checks := []struct{ field, got, want string }{
		{"filled_base", res.FilledBase, "1"},
		{"fill", res.Fill, "full"},
		{"buy gross", res.Buy.GrossQuote, "100"},
		{"sell gross", res.Sell.GrossQuote, "102"},
		{"buy fee", res.Buy.Fee.Amount, "0.1"},
		{"sell fee", res.Sell.Fee.Amount, "0.102"},
		{"buy quote debit", res.RequiredPrefundedBuyQuote, "100.1"},
		{"net", res.NetProfitQuote, "1.798"},
		{"denominator", res.ReturnDenominatorQuote, "100.1"},
		{"pct", res.ReturnOnPurchaseCostPct, "1.7962038"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %q want %q", c.field, c.got, c.want)
		}
	}
	if !res.Positive || !res.Eligible || res.Indicative {
		t.Fatalf("flags: positive=%v eligible=%v indicative=%v", res.Positive, res.Eligible, res.Indicative)
	}
	if len(res.Exclusions) != 0 {
		t.Fatalf("exclusions: %v", res.Exclusions)
	}
	if fmt.Sprint(res.Assumptions) != fmt.Sprint([]string{AsmPreplacedSellBase}) {
		t.Fatalf("assumptions: %v", res.Assumptions)
	}
}

func TestBaseBuyFeeKeepsQuoteDebitAtGrossCost(t *testing.T) {
	r := goldenRoute()
	r.BuyFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BTC", Settlement: SettlementBase}
	res, err := Execute(Request{
		PresetVersion: "demo-preset-1",
		Route:         r, RequestedQuote: "100.10",
		ExecutionBufferQuote: "0", RebalancingQuote: "0",
		PrefundedSellBase: "2",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.RequiredPrefundedBuyQuote != "100" {
		t.Fatalf("buy quote debit %q want 100", res.RequiredPrefundedBuyQuote)
	}
	if res.ReturnDenominatorQuote != "100.1" {
		t.Fatalf("return denominator %q want 100.1", res.ReturnDenominatorQuote)
	}
}

func TestDepthConsumedOnce(t *testing.T) {
	res, err := Execute(Request{
		PresetVersion: "demo-preset-1",
		Route:         goldenRoute(), RequestedQuote: "1000",
		ExecutionBufferQuote: "0", RebalancingQuote: "0",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	// The buy book holds 2 base total; the sell book 2. The budget affords
	// 1.98..., capped by sell depth to 2 and floored to the 0.01 step; the
	// walks must consume each level exactly once.
	for _, leg := range []LegResult{res.Buy, res.Sell} {
		perLevel := map[string]*apd.Decimal{}
		total := apd.New(0, 0)
		for _, f := range leg.Fills {
			q, _, err := apd.NewFromString(f.Quantity)
			if err != nil {
				t.Fatalf("fill quantity: %v", err)
			}
			total, _ = add(total, q)
			if prev, ok := perLevel[f.Price]; ok {
				merged, _ := add(prev, q)
				perLevel[f.Price] = merged
			} else {
				perLevel[f.Price] = q
			}
		}
		if total.Cmp(mustDec(t, leg.FilledBase)) != 0 {
			t.Fatalf("leg %s: fills %s != filled_base %s", leg.Venue, total.Text('f'), leg.FilledBase)
		}
		for _, f := range leg.Fills {
			if perLevel[f.Price].Cmp(mustDec(t, f.Quantity)) != 0 {
				t.Fatalf("level %s consumed more than once", f.Price)
			}
		}
	}
	if res.Buy.GrossQuote != "201" {
		t.Fatalf("buy gross: %s", res.Buy.GrossQuote)
	}
	if res.Sell.GrossQuote != "204" {
		t.Fatalf("sell gross: %s", res.Sell.GrossQuote)
	}
}

func mustDec(t *testing.T, s string) *apd.Decimal {
	t.Helper()
	d, _, err := apd.NewFromString(s)
	if err != nil {
		t.Fatalf("decimal %q: %v", s, err)
	}
	return d
}

// A multi-level book pair shared by the standard-size and randomized tests.
func multiLevelRoute() Route {
	return Route{
		Strategy: StrategyPrefunded,
		Scenario: ScenarioTakerTaker,
		Buy: Leg{
			Venue: "sim-a", Instrument: "BTC/USDT",
			BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
			BookEpoch: "book-a-1", BookVersion: 7,
			SourceTimeMS: 1000, ReceivedAtMS: 1010,
			PriceTick: "0.01", QuantityStep: "0.001",
			MinQuantity: "0.001", MinNotional: "5",
			Levels: []Level{
				{Price: "100.00", Quantity: "0.500"},
				{Price: "100.50", Quantity: "0.500"},
				{Price: "101.00", Quantity: "2.000"},
			},
		},
		Sell: Leg{
			Venue: "sim-b", Instrument: "BTC/USDT",
			BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
			BookEpoch: "book-b-1", BookVersion: 3,
			SourceTimeMS: 1020, ReceivedAtMS: 1030,
			PriceTick: "0.01", QuantityStep: "0.0001",
			MinQuantity: "0.0001", MinNotional: "5",
			Levels: []Level{
				{Price: "102.00", Quantity: "1.500"},
				{Price: "101.50", Quantity: "1.000"},
			},
		},
		BuyFee:  Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: SettlementQuote},
		SellFee: Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: SettlementQuote},
	}
}

func TestStandardSizes(t *testing.T) {
	for _, size := range []string{"100", "1000", "10000"} {
		route := multiLevelRoute()
		res, err := Execute(Request{
			PresetVersion: "demo-preset-1",
			Route:         route, RequestedQuote: size,
			ExecutionBufferQuote: "0", RebalancingQuote: "0",
		})
		if err != nil {
			t.Fatalf("size %s: %v", size, err)
		}
		// Cross-check the money fields against the independent rational
		// reference at the engine's own quantity.
		gb, gs, net, den, p, err := refExecute(route, res.FilledBase, "0", "0")
		if err != nil {
			t.Fatalf("size %s reference: %v", size, err)
		}
		if res.Buy.GrossQuote != gb || res.Sell.GrossQuote != gs ||
			res.NetProfitQuote != net || res.ReturnDenominatorQuote != den ||
			res.ReturnOnPurchaseCostPct != p {
			t.Fatalf("size %s: engine vs reference\nengine: buy=%s sell=%s net=%s den=%s pct=%s\nref:    buy=%s sell=%s net=%s den=%s pct=%s",
				size, res.Buy.GrossQuote, res.Sell.GrossQuote, res.NetProfitQuote,
				res.ReturnDenominatorQuote, res.ReturnOnPurchaseCostPct, gb, gs, net, den, p)
		}
		// Budget invariant: cost plus buy fee never exceeds the request.
		cost, _ := add(mustDec(t, res.Buy.GrossQuote), mustDec(t, res.Buy.Fee.QuoteAmount))
		if cost.Cmp(mustDec(t, size)) > 0 {
			t.Fatalf("size %s: cost+fee %s exceeds budget", size, cost.Text('f'))
		}
		// Depth invariant for the 10000 request: the buy book holds 3
		// base; the budget caps below that, so the fill stays full unless
		// the sell depth (2.5) binds: q_aff ~ 9.9 at ~101 prices; sell
		// depth 2.5 binds -> partial.
		if size == "10000" && res.Fill != "partial" {
			t.Fatalf("size 10000: expected sell-depth partial, got %s", res.Fill)
		}
	}
}

func TestFeeMonotonicity(t *testing.T) {
	rates := []string{"0", "0.0005", "0.001", "0.002", "0.01", "0.05"}
	for _, size := range []string{"100", "1000", "10000"} {
		prev := ""
		for _, rate := range rates {
			route := multiLevelRoute()
			route.BuyFee.RateFraction = rate
			route.SellFee.RateFraction = rate
			res, err := Execute(Request{
				PresetVersion: "demo-preset-1",
				Route:         route, RequestedQuote: size,
				ExecutionBufferQuote: "0", RebalancingQuote: "0",
			})
			if err != nil {
				t.Fatalf("rate %s: %v", rate, err)
			}
			if prev != "" {
				if mustDec(t, res.NetProfitQuote).Cmp(mustDec(t, prev)) > 0 {
					t.Fatalf("size %s: higher fee %s raised net %s above %s", size, rate, res.NetProfitQuote, prev)
				}
			}
			prev = res.NetProfitQuote
		}
	}
}

// randomized route generator with a fixed seed.
func randRoute(rnd *rand.Rand) Route {
	steps := []string{"0.0001", "0.001", "0.01", "0.1", "1"}
	mkLeg := func(name string, ascending bool) Leg {
		n := 1 + rnd.Intn(5)
		levels := []Level{}
		// Strictly ordered prices via cumulative increments: the buy
		// book ascends from a base price, the sell book descends from a
		// higher one.
		p := float64(10+rnd.Intn(150)) + float64(rnd.Intn(100))/100
		if !ascending {
			p += float64(20 + rnd.Intn(80))
		}
		for i := 0; i < n; i++ {
			qty := fmt.Sprintf("%d.%03d", rnd.Intn(3), rnd.Intn(900)+100)
			levels = append(levels, Level{Price: fmtDec(p), Quantity: qty})
			inc := float64(1+rnd.Intn(20)) + float64(rnd.Intn(100))/100
			if ascending {
				p += inc
			} else {
				p -= inc
				if p <= 0.02 {
					break
				}
			}
		}
		return Leg{
			Venue: name, Instrument: "BTC/USDT",
			BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
			BookEpoch: "book-" + name + "-1", BookVersion: int64(1 + rnd.Intn(9)),
			SourceTimeMS: 1000, ReceivedAtMS: 1010,
			PriceTick: "0.01", QuantityStep: steps[rnd.Intn(len(steps))],
			MinQuantity: "0", MinNotional: "0",
			Levels: levels,
		}
	}
	settlements := []string{SettlementQuote, SettlementQuote, SettlementQuote, SettlementBase, SettlementBase, SettlementThird}
	fee := func() Fee {
		set := settlements[rnd.Intn(len(settlements))]
		f := Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: set}
		switch set {
		case SettlementBase:
			if rnd.Intn(2) == 0 {
				f.AssetID = "synthetic:BTC"
				f.QuoteRate = "101.5"
			} else {
				f.AssetID = "synthetic:BTC"
			}
		case SettlementThird:
			f.AssetID = "synthetic:BNB"
			if rnd.Intn(2) == 0 {
				f.QuoteRate = "600"
			}
		}
		return f
	}
	return Route{
		Strategy: StrategyPrefunded,
		Scenario: ScenarioTakerTaker,
		Buy:      mkLeg("sim-a", true),
		Sell:     mkLeg("sim-b", false),
		BuyFee:   fee(),
		SellFee:  fee(),
	}
}

func fmtDec(p float64) string {
	s := fmt.Sprintf("%.2f", p)
	return canonicalString(s)
}

func TestRandomizedCrossCheck(t *testing.T) {
	rnd := rand.New(rand.NewSource(20261208))
	sizes := []string{"100", "1000", "10000"}
	for i := 0; i < 300; i++ {
		route := randRoute(rnd)
		size := sizes[rnd.Intn(len(sizes))]
		req := Request{PresetVersion: "demo-preset-1", Route: route, RequestedQuote: size,
			ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		if route.BuyFee.Settlement == SettlementBase || route.SellFee.Settlement == SettlementBase {
			req.PrefundedSellBase = "1000000"
		}
		res, err := Execute(req)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		if res.FilledBase == "0" {
			continue
		}
		// Step invariant: the quantity is an exact multiple of both
		// steps, checked by exact rational remainder.
		for _, leg := range []Leg{route.Buy, route.Sell} {
			ok, err := stepMultipleRat(res.FilledBase, leg.QuantityStep)
			if err != nil {
				t.Fatalf("case %d: %v", i, err)
			}
			if !ok {
				t.Fatalf("case %d: quantity %s is not a multiple of step %s", i, res.FilledBase, leg.QuantityStep)
			}
		}
		// Unknown third-asset conversion: no fee quote, marked excluded.
		if route.BuyFee.Settlement == SettlementThird && route.BuyFee.QuoteRate == "" {
			if res.Buy.Fee.QuoteAmount != "" {
				t.Fatalf("case %d: unknown conversion emitted a fee", i)
			}
		}
		// Money cross-check against the rational reference. The
		// reference mirrors every settlement rule including the
		// base-fee vwap algebra.
		gb, gs, net, den, p, err := refExecute(route, res.FilledBase, "0", "0")
		if err != nil {
			t.Fatalf("case %d reference: %v", i, err)
		}
		expNet := net
		if res.Buy.GrossQuote != gb || res.Sell.GrossQuote != gs {
			t.Fatalf("case %d gross: engine buy=%s sell=%s; ref buy=%s sell=%s",
				i, res.Buy.GrossQuote, res.Sell.GrossQuote, gb, gs)
		}
		if res.NetProfitQuote != expNet || res.ReturnDenominatorQuote != den || res.ReturnOnPurchaseCostPct != p {
			t.Fatalf("case %d money: engine net=%s den=%s pct=%s; ref net=%s den=%s pct=%s",
				i, res.NetProfitQuote, res.ReturnDenominatorQuote, res.ReturnOnPurchaseCostPct, expNet, den, p)
		}
		// Budget invariant: buy cost plus any KNOWN buy fee never exceeds
		// the request.
		if res.Buy.Fee.QuoteAmount != "" {
			cost, _ := add(mustDec(t, res.Buy.GrossQuote), mustDec(t, res.Buy.Fee.QuoteAmount))
			if cost.Cmp(mustDec(t, size)) > 0 {
				t.Fatalf("case %d: cost+fee %s exceeds budget %s", i, cost.Text('f'), size)
			}
		} else {
			if mustDec(t, res.Buy.GrossQuote).Cmp(mustDec(t, size)) > 0 {
				t.Fatalf("case %d: cost exceeds budget", i)
			}
		}
		// Depth invariant: the sell side must not be consumed twice.
		if len(res.Sell.Fills) > len(route.Sell.Levels) {
			t.Fatalf("case %d: more sell fills than levels", i)
		}
	}
}

func TestExclusionStates(t *testing.T) {
	cases := []struct {
		name string
		req  Request
		want []string
		fill string
		elig bool
	}{
		{
			name: "unknown fee rate",
			req: func() Request {
				r := goldenRoute()
				r.BuyFee.RateFraction = ""
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclUnknownFeeRate},
			fill: "full", elig: false,
		},
		{
			name: "third fee unknown conversion",
			req: func() Request {
				r := goldenRoute()
				r.SellFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BNB", Settlement: SettlementThird}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclUnknownFeeConversion},
			fill: "full", elig: false,
		},
		{
			name: "base fee requires prefunded balance",
			req: func() Request {
				r := goldenRoute()
				r.BuyFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BTC", Settlement: SettlementBase}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclPrefundedBaseRequired},
			fill: "full", elig: false,
		},
		{
			name: "base fee insufficient prefunded balance",
			req: func() Request {
				r := goldenRoute()
				r.BuyFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BTC", Settlement: SettlementBase}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
					PrefundedSellBase: "0.5"}
			}(),
			want: []string{ExclInsufficientPrefundedBase},
			fill: "full", elig: false,
		},
		{
			name: "min notional violated",
			req: func() Request {
				r := goldenRoute()
				r.Buy.MinNotional = "200"
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclMinNotional},
			fill: "full", elig: false,
		},
		{
			name: "min quantity violated",
			req: func() Request {
				r := goldenRoute()
				r.Sell.MinQuantity = "2"
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclMinQuantity},
			fill: "full", elig: false,
		},
		{
			name: "zero quantity",
			req: func() Request {
				r := goldenRoute()
				r.Buy.Levels = []Level{{Price: "100", Quantity: "0.005"}}
				r.Sell.Levels = []Level{{Price: "102", Quantity: "0.005"}}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclZeroQuantity, ExclBuyDepth, ExclMinQuantity, ExclMinNotional},
			fill: "partial", elig: false,
		},
		{
			name: "sell depth partial",
			req: func() Request {
				r := goldenRoute()
				r.Sell.Levels = []Level{{Price: "102", Quantity: "0.5"}}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "1000", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclBuyDepth, ExclSellDepth},
			fill: "partial", elig: false,
		},
		{
			name: "buy depth partial",
			req: func() Request {
				r := goldenRoute()
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "10000", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclBuyDepth},
			fill: "partial", elig: false,
		},
		{
			name: "maker scenario stays hypothetical",
			req: func() Request {
				r := goldenRoute()
				r.Scenario = ScenarioMakerTaker
				r.BuyFee.RateFraction = "0.0001"
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{},
			fill: "full", elig: false,
		},
		{
			name: "transfer incomplete",
			req: func() Request {
				return Request{PresetVersion: "demo-preset-1", Route: Route{
					Strategy: StrategyTransfer, Scenario: ScenarioTakerTaker,
					Buy: goldenRoute().Buy, Sell: goldenRoute().Sell,
					BuyFee: goldenRoute().BuyFee, SellFee: goldenRoute().SellFee,
				}, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
					Transfer: &Transfer{Network: "synthetic:net", Source: "synthetic:catalog", CheckedAtMS: 1780000000000}}
			}(),
			want: []string{ExclIncompleteTransferFee, ExclIncompleteTransferLatency, ExclIncompleteTransferAvail},
			fill: "full", elig: false,
		},
		{
			name: "sell base fee requires prefunded balance",
			req: func() Request {
				r := goldenRoute()
				r.SellFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BTC", Settlement: SettlementBase}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{ExclPrefundedBaseRequired},
			fill: "full", elig: false,
		},
		{
			name: "sell base fee insufficient balance",
			req: func() Request {
				r := goldenRoute()
				r.SellFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BTC", Settlement: SettlementBase}
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0", PrefundedSellBase: "1"}
			}(),
			want: []string{ExclInsufficientPrefundedBase},
			fill: "full", elig: false,
		},
		{
			name: "break-even is not positive",
			req: func() Request {
				r := goldenRoute()
				r.Sell.Levels = []Level{{Price: "100", Quantity: "2"}}
				r.BuyFee.RateFraction = "0"
				r.SellFee.RateFraction = "0"
				return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
			}(),
			want: []string{},
			fill: "full", elig: true,
		},
		{
			name: "transfer with known fee",
			req: func() Request {
				g := goldenRoute()
				g.Strategy = StrategyTransfer
				return Request{PresetVersion: "demo-preset-1", Route: g, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
					Transfer: &Transfer{Network: "synthetic:net", FeeKnown: true, FeeQuote: "0.5",
						LatencyKnown: true, LatencyMS: 300000,
						AvailabilityKnown: true, Availability: "available",
						Source: "synthetic:catalog", CheckedAtMS: 1780000000000}}
			}(),
			want: []string{},
			fill: "full", elig: false,
		},
	}
	for _, c := range cases {
		res, err := Execute(c.req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if res.Fill != c.fill {
			t.Errorf("%s: fill %q want %q", c.name, res.Fill, c.fill)
		}
		if res.Eligible != c.elig {
			t.Errorf("%s: eligible %v want %v", c.name, res.Eligible, c.elig)
		}
		if strings.Join(res.Exclusions, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: exclusions %v want %v", c.name, res.Exclusions, c.want)
		}
		// Every computed route must state positivity: the break-even
		// case proves a zero net is never positive.
		if res.NetProfitQuote == "0" && res.Positive {
			t.Errorf("%s: break-even net reported positive", c.name)
		}
		if res.NetProfitQuote != "" && res.NetProfitQuote != "0" && res.NetProfitQuote[0] != '-' && !res.Positive {
			t.Errorf("%s: known positive net %s reported not positive", c.name, res.NetProfitQuote)
		}
	}
	// Transfer results are indicative and charge the known fee.
	g := goldenRoute()
	g.Strategy = StrategyTransfer
	res, err := Execute(Request{PresetVersion: "demo-preset-1", Route: g, RequestedQuote: "100.10",
		ExecutionBufferQuote: "0", RebalancingQuote: "0",
		Transfer: &Transfer{Network: "synthetic:net", FeeKnown: true, FeeQuote: "0.5",
			LatencyKnown: true, LatencyMS: 300000,
			AvailabilityKnown: true, Availability: "available",
			Source: "synthetic:catalog", CheckedAtMS: 1780000000000}})
	if err != nil {
		t.Fatalf("transfer known: %v", err)
	}
	if !res.Indicative {
		t.Fatalf("transfer known: not indicative")
	}
	if res.NetProfitQuote != "1.298" {
		t.Fatalf("transfer known: net %s want 1.298", res.NetProfitQuote)
	}
}

func TestThirdFeeHighQuoteRate(t *testing.T) {
	// A sub-quantum positive fee charges the minimum 8-decimal unit:
	// apd Quantize would zero the coefficient; the exact rational
	// ceiling must not.
	r := goldenRoute()
	r.BuyFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BNB", Settlement: SettlementThird, QuoteRate: "300000000"}
	res, err := Execute(Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "103",
		ExecutionBufferQuote: "0", RebalancingQuote: "0", PrefundedSellBase: "2"})
	if err != nil {
		t.Fatalf("high rate: %v", err)
	}
	if res.Buy.Fee.Amount != "0.00000001" {
		t.Fatalf("fee amount: %s want 0.00000001", res.Buy.Fee.Amount)
	}
	if res.Buy.Fee.QuoteAmount != "3" {
		t.Fatalf("fee quote debit: %s want 3", res.Buy.Fee.QuoteAmount)
	}
	// The minimum-unit debit is charged in full: net = 102 - 100 - 3 - 0.102.
	if res.NetProfitQuote != "-1.102" {
		t.Fatalf("net: %s want -1.102", res.NetProfitQuote)
	}
	if res.Positive {
		t.Fatalf("negative net reported positive")
	}
}

func TestThirdFeeExactBudget(t *testing.T) {
	// The post-rounding fee still fits the exact budget: the monotone
	// search must accept the full unit where the epsilon reserve
	// rejected it (round-2 HIGH 2 probe).
	r := goldenRoute()
	r.BuyFee = Fee{RateFraction: "0.001", AssetID: "synthetic:BNB", Settlement: SettlementThird, QuoteRate: "600"}
	res, err := Execute(Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.100002",
		ExecutionBufferQuote: "0", RebalancingQuote: "0", PrefundedSellBase: "2"})
	if err != nil {
		t.Fatalf("exact budget: %v", err)
	}
	if res.FilledBase != "1" || res.Fill != "full" {
		t.Fatalf("sizing: filled %s fill %s want 1/full", res.FilledBase, res.Fill)
	}
	if res.Buy.Fee.Amount != "0.00016667" {
		t.Fatalf("fee amount: %s", res.Buy.Fee.Amount)
	}
	if res.Buy.Fee.QuoteAmount != "0.100002" {
		t.Fatalf("fee debit: %s want 0.100002", res.Buy.Fee.QuoteAmount)
	}
	// One more step unit must not fit: the budget is exactly consumed.
	if res.Buy.GrossQuote != "100" {
		t.Fatalf("gross: %s", res.Buy.GrossQuote)
	}
}

func TestThirdFeeZeroRateIsNoFee(t *testing.T) {
	r := goldenRoute()
	r.BuyFee = Fee{RateFraction: "0", AssetID: "synthetic:BNB", Settlement: SettlementThird, QuoteRate: "600"}
	res, err := Execute(Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10",
		ExecutionBufferQuote: "0", RebalancingQuote: "0"})
	if err != nil {
		t.Fatalf("zero rate: %v", err)
	}
	if res.Buy.Fee.Amount != "0" || res.Buy.Fee.QuoteAmount != "0" {
		t.Fatalf("zero-rate fee: %+v", res.Buy.Fee)
	}
	if res.NetProfitQuote != "1.898" {
		t.Fatalf("net: %s want 1.898", res.NetProfitQuote)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		req  Request
	}{
		{"unsorted asks", func() Request {
			r := goldenRoute()
			r.Buy.Levels = []Level{{Price: "101", Quantity: "1"}, {Price: "100", Quantity: "1"}}
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"asset mismatch", func() Request {
			r := goldenRoute()
			r.Sell.BaseAssetID = "synthetic:ETH"
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"bad decimal", func() Request {
			r := goldenRoute()
			r.Buy.PriceTick = "0.0.1"
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"unknown settlement", func() Request {
			r := goldenRoute()
			r.BuyFee.Settlement = "in-kind"
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"transfer data on prefunded", func() Request {
			r := goldenRoute()
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
				Transfer: &Transfer{Network: "synthetic:net"}}
		}()},
		{"transfer route without data", func() Request {
			r := goldenRoute()
			r.Strategy = StrategyTransfer
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"negative request", Request{PresetVersion: "demo-preset-1", Route: goldenRoute(), RequestedQuote: "-100", ExecutionBufferQuote: "0", RebalancingQuote: "0"}},
		{"off-tick price", func() Request {
			r := goldenRoute()
			r.Sell.Levels = []Level{{Price: "102.009", Quantity: "2"}}
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"quote fee on wrong asset", func() Request {
			r := goldenRoute()
			r.BuyFee.AssetID = "synthetic:BNB"
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"book version beyond counter range", func() Request {
			r := goldenRoute()
			r.Buy.BookVersion = 9007199254740992
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
		{"transfer latency zero when known", func() Request {
			g := goldenRoute()
			g.Strategy = StrategyTransfer
			return Request{PresetVersion: "demo-preset-1", Route: g, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
				Transfer: &Transfer{Network: "synthetic:net", Source: "synthetic:catalog", CheckedAtMS: 1780000000000, LatencyKnown: true, LatencyMS: 0}}
		}()},
		{"missing preset version", Request{Route: goldenRoute(), RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}},
		{"transfer without source", func() Request {
			g := goldenRoute()
			g.Strategy = StrategyTransfer
			return Request{PresetVersion: "demo-preset-1", Route: g, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
				Transfer: &Transfer{Network: "synthetic:net", FeeKnown: true, FeeQuote: "0.5",
					LatencyKnown: true, LatencyMS: 300000,
					AvailabilityKnown: true, Availability: "available", CheckedAtMS: 1780000000000}}
		}()},
		{"transfer checked_at_ms zero", func() Request {
			g := goldenRoute()
			g.Strategy = StrategyTransfer
			return Request{PresetVersion: "demo-preset-1", Route: g, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
				Transfer: &Transfer{Network: "synthetic:net", Source: "synthetic:catalog", CheckedAtMS: 0}}
		}()},
		{"transfer checked_at_ms beyond counter range", func() Request {
			g := goldenRoute()
			g.Strategy = StrategyTransfer
			return Request{PresetVersion: "demo-preset-1", Route: g, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0",
				Transfer: &Transfer{Network: "synthetic:net", Source: "synthetic:catalog", CheckedAtMS: maxCounter + 1}}
		}()},
		{"unknown strategy", func() Request {
			r := goldenRoute()
			r.Strategy = "triangular"
			return Request{PresetVersion: "demo-preset-1", Route: r, RequestedQuote: "100.10", ExecutionBufferQuote: "0", RebalancingQuote: "0"}
		}()},
	}
	for _, c := range cases {
		if _, err := Execute(c.req); err == nil {
			t.Errorf("%s: expected error", c.name)
		}
	}
}

func TestJsonNumberEqualityIsExact(t *testing.T) {
	// Fixture numbers compare as exact rationals: 7 equals 7.0 and 3e0,
	// while integers a float64 would collapse stay unequal.
	// Exercise the case comparison rule itself, not the stdlib it uses:
	// a lexical-revert mutation of jsonEqual must turn this red.
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"7", "7.0", true},
		{"3", "3e0", true},
		{"9007199254740991", "9007199254740991.0", true},
		{"9007199254740992", "9007199254740993", false},
		{"1", "2", false},
	} {
		got := jsonEqual(json.Number(c.a), json.Number(c.b))
		if got != c.want {
			t.Errorf("jsonEqual(%s, %s): got %v want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestRatEngineStringRejectsNonTerminating(t *testing.T) {
	// The engine never silently truncates: a value needing more than 60
	// fractional digits is an error.
	third := new(big.Rat).SetFrac(big.NewInt(1), big.NewInt(3))
	if _, err := ratEngineString(third); err == nil {
		t.Fatal("1/3 rendered without an error")
	}
	tiny := new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(2), big.NewInt(61), nil))
	if _, err := ratEngineString(tiny); err == nil {
		t.Fatal("1/2^61 rendered without an error")
	}
	half := new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(2), big.NewInt(60), nil))
	s, err := ratEngineString(half)
	if err != nil {
		t.Fatalf("1/2^60 should terminate: %v", err)
	}
	if s == "" {
		t.Fatal("1/2^60 rendered empty")
	}
}

func TestCanonicalPositive(t *testing.T) {
	for in, want := range map[string]string{"100": "100", "100.0": "100", "100.10": "100.1", "0.5": "0.5"} {
		got, err := CanonicalPositive(in)
		if err != nil || got != want {
			t.Errorf("CanonicalPositive(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "0.0", "-1", "1e2", "01", "1.", ".5"} {
		if got, err := CanonicalPositive(in); err == nil {
			t.Errorf("CanonicalPositive(%q) = %q, want error", in, got)
		}
	}
}
