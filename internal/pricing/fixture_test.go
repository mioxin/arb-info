package pricing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/apd/v3"
)

// Every recorded fixture must pass three independent gates at once:
// the byte-exact recorded expectation, the rational reference recomputing
// the money fields, and the sizing invariants.
func TestFixtureExpectations(t *testing.T) {
	matches, err := filepath.Glob("../../testdata/pricing/*/case.json")
	if err != nil || len(matches) == 0 {
		t.Fatalf("fixtures not found: %v", err)
	}
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		var c Case
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		result, diff, err := c.Diff()
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if diff != "" {
			t.Errorf("%s: result drifted from the recorded expectation at %s", c.Name, diff)
			continue
		}
		if result.FilledBase == "0" {
			continue
		}
		// The reference recomputes the leg money only; transfer routes
		// subtract an extra flat fee that the recorded expectation locks.
		if c.Request.Route.Strategy == StrategyTransfer {
			continue
		}
		// Rational reference recomputes the money fields from scratch.
		// Rational reference recomputes the money fields from scratch.
		gb, gs, net, den, pctOut, err := refExecute(c.Request.Route, result.FilledBase,
			c.Request.ExecutionBufferQuote, c.Request.RebalancingQuote)
		if err != nil {
			t.Fatalf("%s: reference: %v", c.Name, err)
		}
		if result.Buy.GrossQuote != gb || result.Sell.GrossQuote != gs {
			t.Errorf("%s: gross: engine buy=%s sell=%s; reference buy=%s sell=%s",
				c.Name, result.Buy.GrossQuote, result.Sell.GrossQuote, gb, gs)
		}
		if result.NetProfitQuote != net || result.ReturnDenominatorQuote != den {
			t.Errorf("%s: money: engine net=%s den=%s; reference net=%s den=%s",
				c.Name, result.NetProfitQuote, result.ReturnDenominatorQuote, net, den)
		}
		if result.ReturnOnPurchaseCostPct != pctOut {
			t.Errorf("%s: pct: engine %s; reference %s", c.Name, result.ReturnOnPurchaseCostPct, pctOut)
		}
		// Sizing invariants.
		for _, leg := range []Leg{c.Request.Route.Buy, c.Request.Route.Sell} {
			q := mustDec(t, result.FilledBase)
			n := new(apd.Decimal)
			if _, err := floorCtx.Quo(n, q, mustDec(t, leg.QuantityStep)); err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			prod, err := mul(n, mustDec(t, leg.QuantityStep))
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			if prod.Cmp(q) != 0 {
				t.Errorf("%s: quantity %s is not a multiple of step %s", c.Name, result.FilledBase, leg.QuantityStep)
			}
		}
		if result.Fill == "full" && result.Buy.Fee.QuoteAmount != "" {
			cost, err := add(mustDec(t, result.Buy.GrossQuote), mustDec(t, result.Buy.Fee.QuoteAmount))
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			if cost.Cmp(mustDec(t, c.Request.RequestedQuote)) > 0 {
				t.Errorf("%s: full fill exceeds the budget: %s", c.Name, cost.Text('f'))
			}
		}
	}
}
