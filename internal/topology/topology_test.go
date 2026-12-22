package topology

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func demo(t *testing.T) Config {
	t.Helper()
	c, err := Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestResolveCanonicalizesAndRejectsUnknownViews(t *testing.T) {
	c := demo(t)
	cases := []struct {
		preset, size, want string
		err                bool
	}{
		{"", "", "demo-preset-1|100", false},
		{"", "100.00", "demo-preset-1|100", false},
		{"demo-preset-1", "1000", "demo-preset-1|1000", false},
		{"demo-preset-2", "500.0", "demo-preset-2|500", false},
		{"demo-preset-2", "", "", true}, // the default size is not offered by preset 2
		{"", "250", "", true},
		{"unknown", "100", "", true},
		{"", "-1", "", true},
		{"", "abc", "", true},
	}
	for _, tc := range cases {
		v, err := c.Resolve(tc.preset, tc.size)
		if tc.err {
			if !errors.Is(err, ErrUnknownView) {
				t.Errorf("Resolve(%q, %q) = %v, %v; want ErrUnknownView", tc.preset, tc.size, v, err)
			}
			continue
		}
		if err != nil || v.Key() != tc.want {
			t.Errorf("Resolve(%q, %q) = %q, %v; want %q", tc.preset, tc.size, v.Key(), err, tc.want)
		}
	}
}

func TestInstancesExpandEveryAssetPresetAndSize(t *testing.T) {
	c := demo(t)
	ins, err := c.Instances("ep1", func() int64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, in := range ins {
		keys = append(keys, in.View.Key())
		if in.Partition != "synthetic_BTC" || !strings.HasPrefix(in.Config.EpisodePrefix, "ep1.synthetic_BTC."+in.View.PresetVersion+"."+in.View.RequestedQuote) {
			t.Errorf("instance %+v has partition %s prefix %s", in.View, in.Partition, in.Config.EpisodePrefix)
		}
	}
	if got := strings.Join(keys, ","); got != "demo-preset-1|100,demo-preset-1|1000,demo-preset-2|500" {
		t.Fatalf("views %s", got)
	}
	if _, err := c.Instances("", func() int64 { return 0 }); err == nil {
		t.Fatal("an empty epoch must be rejected")
	}
}

func TestLoadRejectsUnknownFieldsAndBadDefaults(t *testing.T) {
	c := demo(t)
	c.Default = View{PresetVersion: "demo-preset-1", RequestedQuote: "7"}
	if err := c.normalize(); err == nil {
		t.Fatal("a default view outside the presets must be rejected")
	}
	c = demo(t)
	c.Presets[0].Sizes = []string{"100", "100.0"}
	if err := c.normalize(); err == nil {
		t.Fatal("sizes equal in canonical form must be rejected")
	}
	c = demo(t)
	second := c.Assets[0]
	second.AssetID = "synthetic_BTC"
	c.Assets = append(c.Assets, second)
	if err := c.normalize(); err == nil {
		t.Fatal("assets sharing a subject partition must be rejected")
	}
}

func TestInstancesForExpandsEveryVenuePair(t *testing.T) {
	c := demo(t)
	a := &c.Assets[0]
	a.Venues = append(a.Venues, "okx")
	a.Markets["okx"] = a.Markets["binance"]
	for i := range c.Presets {
		c.Presets[i].Fees["okx"] = c.Presets[i].Fees["binance"]
	}
	ins, err := c.InstancesFor(a.AssetID, "42", func() int64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	pairs := map[string]int{}
	for _, in := range ins {
		pairs[strings.Join(in.Venues, "+")]++
		if in.Config.Epoch != "42" || !strings.HasPrefix(in.Config.EpisodePrefix, "42.synthetic_BTC.") {
			t.Errorf("instance %v has epoch %s prefix %s", in.Venues, in.Config.Epoch, in.Config.EpisodePrefix)
		}
	}
	want := map[string]int{"binance+bybit": 3, "binance+okx": 3, "bybit+okx": 3}
	if len(pairs) != len(want) {
		t.Fatalf("pairs %v, want %v", pairs, want)
	}
	for k, n := range want {
		if pairs[k] != n {
			t.Fatalf("pairs %v, want %v", pairs, want)
		}
	}
	if _, err := c.InstancesFor("synthetic:ETH", "42", func() int64 { return 0 }); err == nil {
		t.Fatal("an unknown asset must be rejected")
	}
}

func TestNormalizeRejectsReservedTokensAndTooFewVenues(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"reserved token": func(c *Config) { c.Assets[0].AssetID = "__consumers__" },
		"one venue":      func(c *Config) { c.Assets[0].Venues = c.Assets[0].Venues[:1] },
		"repeated venue": func(c *Config) { c.Assets[0].Venues = []string{"binance", "binance"} },
	} {
		c := demo(t)
		mutate(&c)
		if err := c.normalize(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPresetProvenanceAndQuoteAsset(t *testing.T) {
	c := demo(t)
	if got := c.QuoteAssetID(); got != "synthetic:USDT" {
		t.Fatalf("QuoteAssetID() = %q, want synthetic:USDT", got)
	}
	for name, mutate := range map[string]func(*Config){
		"missing fee_source":     func(c *Config) { c.Presets[0].FeeSource = "" },
		"blank fee_source":       func(c *Config) { c.Presets[0].FeeSource = "  " },
		"control in fee_source":  func(c *Config) { c.Presets[0].FeeSource = "a\nb" },
		"missing reviewed_on":    func(c *Config) { c.Presets[1].ReviewedOn = "" },
		"datetime reviewed_on":   func(c *Config) { c.Presets[0].ReviewedOn = "2026-12-21T00:00:00Z" },
		"short reviewed_on":      func(c *Config) { c.Presets[0].ReviewedOn = "2026-1-2" },
		"impossible reviewed_on": func(c *Config) { c.Presets[0].ReviewedOn = "2026-02-30" },
		"second quote asset": func(c *Config) {
			m := c.Assets[0].Markets["bybit"]
			m.QuoteAssetID = "synthetic:USDC"
			c.Assets[0].Markets["bybit"] = m
		},
		"venue without market": func(c *Config) { delete(c.Assets[0].Markets, "bybit") },
		"empty quote asset": func(c *Config) {
			m := c.Assets[0].Markets["binance"]
			m.QuoteAssetID = ""
			c.Assets[0].Markets["binance"] = m
		},
	} {
		c := demo(t)
		mutate(&c)
		if err := c.normalize(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c = demo(t)
	c.Presets[0].FeeSource = "https://example.com/fees"
	if err := c.normalize(); err != nil {
		t.Fatalf("a URL fee_source: %v", err)
	}
}

func TestLoadRequiresPresetProvenance(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "topology.json")
	// A file of an older release has no fee_source: the rollout is
	// all-at-once, so it must not load.
	old := strings.ReplaceAll(string(raw), `"fee_source"`, `"unused_source"`)
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a topology with an unknown field and no fee_source loaded")
	}
}
