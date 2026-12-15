package marketdata

import (
	"path/filepath"
	"testing"
)

// duplicateMarkets returns every exchange:instrument that more than one of
// the given feeds files collects.
func duplicateMarkets(files map[string]FeedsFile) map[string][]string {
	byMarket := map[string][]string{}
	for path, f := range files {
		for _, m := range f.Markets {
			key := m.Exchange + ":" + m.Instrument
			byMarket[key] = append(byMarket[key], path)
		}
	}
	dups := map[string][]string{}
	for key, paths := range byMarket {
		if len(paths) > 1 {
			dups[key] = paths
		}
	}
	return dups
}

func TestDuplicateMarketsFindsASharedMarket(t *testing.T) {
	a := FeedsFile{Markets: []MarketConfig{{Exchange: "okx", Instrument: "BTC/USDT"}, {Exchange: "okx", Instrument: "ETH/USDT"}}}
	b := FeedsFile{Markets: []MarketConfig{{Exchange: "bybit", Instrument: "BTC/USDT"}}}
	if d := duplicateMarkets(map[string]FeedsFile{"a": a, "b": b}); len(d) != 0 {
		t.Fatalf("distinct markets reported: %v", d)
	}
	c := FeedsFile{Markets: []MarketConfig{{Exchange: "okx", Instrument: "ETH/USDT"}}}
	if d := duplicateMarkets(map[string]FeedsFile{"a": a, "c": c}); len(d) != 1 || len(d["okx:ETH/USDT"]) != 2 {
		t.Fatalf("shared market not reported: %v", d)
	}
}

// TestNoMarketHasTwoCollectors guards the static collection rule
// (docs/decisions/partitions.md): within one deployment's feeds files a
// venue market appears in one file only, so no two market-data processes
// write the same book. The demo and qa-coverage stacks are separate
// deployments and are checked separately. Runtime detection of duplicate
// collection writers is deferred to stage 11.
func TestNoMarketHasTwoCollectors(t *testing.T) {
	for _, set := range []struct {
		pattern  string
		required bool
	}{
		{"../../deploy/feeds/*.json", true},
		{"../../qa/coverage/feeds-*.json", false}, // added with qa-coverage
	} {
		paths, err := filepath.Glob(set.pattern)
		if err != nil {
			t.Fatal(err)
		}
		if set.required && len(paths) == 0 {
			t.Fatalf("no feeds files match %s", set.pattern)
		}
		files := map[string]FeedsFile{}
		for _, path := range paths {
			if files[path], err = LoadFeeds(path); err != nil {
				t.Fatal(err)
			}
		}
		if d := duplicateMarkets(files); len(d) != 0 {
			t.Errorf("%s: markets collected twice: %v", set.pattern, d)
		}
	}
}
