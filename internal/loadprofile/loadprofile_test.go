package loadprofile

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/partition"
	"github.com/mioxin/arb-info/internal/topology"
)

const (
	root        = "../.."
	profileFile = root + "/qa/load/profile.yaml"
)

// loadEdited loads the committed profile with one piece of text replaced.
func loadEdited(t *testing.T, old, new string) (Profile, error) {
	t.Helper()
	raw, err := os.ReadFile(profileFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), old) != 1 {
		t.Fatalf("%q is not once in the profile", old)
	}
	path := filepath.Join(t.TempDir(), "profile.yaml")
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), old, new, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(root, path)
}

func TestRefusedProfiles(t *testing.T) {
	for name, tc := range map[string]struct{ old, new, want string }{
		"unknown field":          {"engines: 2", "engines: 2\nengine_count: 2", "field engine_count not found"},
		"unknown nested field":   {"goal: 5", "goal: 5, gaol: 5", "field gaol not found"},
		"second document":        {"engines: 2", "engines: 2\n---\nengines: 3", "more than one YAML document"},
		"live, no venues":        {"label: synthetic", "label: live", "needs two approved_live_venues, catalog.yaml has 0"},
		"missing recovery":       {"recovery: {rpo: 1h, rto: 4h, rto_scripted: 3h, archive_timeout: 5m}", "", "recovery is missing"},
		"missing target":         {"rpo: 1h, ", "", "recovery.rpo is missing"},
		"null target":            {"rto: 4h", "rto: null", "recovery.rto is missing"},
		"zero target":            {"rpo: 1h", "rpo: 0s", "recovery.rpo is 0s"},
		"missing zero rule":      {"  restarts: 0\n", "", "rules.restarts is missing"},
		"missing flag":           {"  pruning_seen: true\n", "", "rules.pruning_seen is missing"},
		"six streams":            {"per_account: 5", "per_account: 6", "an account may open 1 to 5 streams"},
		"session too long":       {"relogin_every: 8h", "relogin_every: 12h", "shorter than a session"},
		"short soak":             {"total: 26h", "total: 24h", "below warmup plus window, 24h30m0s"},
		"small reserve":          {`prefunded_sell_base: "200"`, `prefunded_sell_base: "20"`, "size 10000 needs 150.12"},
		"reserve without margin": {`prefunded_sell_base: "200"`, `prefunded_sell_base: "110"`, "size 10000 needs 150.12"},
		"depth below zero":       {"depth_levels: 50", "depth_levels: 9992", "reach a price of zero"},
		"clocks not checked":     {"require_synchronized: true", "require_synchronized: false", "must be true"},
		"pruning not checked":    {"pruning_seen: true", "pruning_seen: false", "must be true"},
		"smaller burst":          {"share: 1.0", "share: 0.2", "must not be below input.opportunity.share"},
		"broken share":           {"share: 0.3", "share: 0.25", "of 10 assets is not a whole number"},
		"unknown venue":          {"venues: [binance,", "venues: [kraken,", `no synthetic feed for "kraken"`},
		"too many assets":        {"assets: 10", "assets: 11", "has 10 on all venues"},
		"duration without unit":  {"step: 10m", "step: 10", "cannot unmarshal !!int"},
		"burst for a stranger":   {"bitget: 20", "kraken: 20", "burst.updates_per_s.bitget"},
		"no login when it runs":  {"relogin_every: 90s", "relogin_every: 3m", "functional.duration must exceed"},
		"no functional assets":   {", assets: 5, opportunity_share: 0.4}", ", opportunity_share: 0.4}", "functional.assets is missing"},
		"no functional share":    {", opportunity_share: 0.4}", "}", "functional.opportunity_share is missing"},
		"an engine without work": {"assets: 5", "assets: 1", "functional.assets is 1, want the number of engines, 2, to input.assets, 10"},
		"larger than the input":  {"assets: 5", "assets: 11", "functional.assets is 11, want"},
		"no functional signals":  {"opportunity_share: 0.4", "opportunity_share: 0", "functional.opportunity_share is 0"},
		"half an asset open":     {"opportunity_share: 0.4", "opportunity_share: 0.3", "functional.opportunity_share of 5 assets is not a whole number"},
		"floor off the ramp":     {"floor: 2", "floor: 7", "ramp.floor 7 is not a step"},
		"goal off the ramp":      {"goal: 5", "goal: 7", "ramp.goal 7 is not a step"},
		"no share of answers":    {"current_share_min: 0.95", "current_share_min: 0", "rules.current_share_min is 0"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadEdited(t, tc.old, tc.new); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestSoakNeedsRateAndRegion(t *testing.T) {
	const rate, region = "soak: {updates_per_s: null", "region: null"
	for name, tc := range map[string]struct{ old, new string }{
		"both null": {rate, rate},
		"no region": {rate, "soak: {updates_per_s: 5"},
		"no rate":   {region, "region: XX"},
	} {
		p, err := loadEdited(t, tc.old, tc.new)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := p.Render(RunSoak, 0); err == nil || !strings.Contains(err.Error(), "a soak needs") {
			t.Errorf("%s: got %v, want a refusal", name, err)
		}
	}
	p, err := loadEdited(t, rate, "soak: {updates_per_s: 5")
	if err != nil {
		t.Fatal(err)
	}
	country := "XX"
	p.Environment.Region = &country
	files, err := p.Render(RunSoak, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := files.Feeds["okx"].Markets[0].Synthetic.Rate; got != 5 {
		t.Errorf("the soak runs at %d updates/s, want the profile's 5", got)
	}
	if _, err := p.Render(RunSoak, 2); err == nil {
		t.Error("a soak accepted another rate than the profile's")
	}
}

func TestRenderRefusesBadRuns(t *testing.T) {
	p, err := Load(root, profileFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		run  string
		rate int
	}{{"", 2}, {"ramp", 2}, {RunSteady, 0}, {RunBurst, -1}, {RunSteady, maxRate + 1}} {
		if _, err := p.Render(tc.run, tc.rate); err == nil {
			t.Errorf("render accepted run %q at %d", tc.run, tc.rate)
		}
	}
}

// TestRenderedFiles writes a burst run and reads it back with the loaders
// of the services. The feeds loader ignores unknown fields, so the values
// are compared as well.
func TestRenderedFiles(t *testing.T) {
	p, err := Load(root, profileFile)
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.Render(RunBurst, 2)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := files.Write(dir); err != nil {
		t.Fatal(err)
	}

	topo, err := topology.Load(filepath.Join(dir, "topology.json"))
	if err != nil {
		t.Fatal(err)
	}
	partitions, err := partition.LoadFile(filepath.Join(dir, "partitions.json"))
	if err != nil {
		t.Fatal(err)
	}
	instances, err := topo.Instances("1", func() int64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	if pairs := len(instances) / len(p.Presets.Sizes); pairs != 60 {
		t.Errorf("the topology has %d venue pairs, want 60", pairs)
	}
	if topo.MaxAgeMS != 2000 || topo.MaxLegDifferenceMS != 500 || len(topo.Presets) != 1 ||
		!reflect.DeepEqual(topo.Presets[0].Sizes, p.Presets.Sizes) || !reflect.DeepEqual(topo.Presets[0].Fees, p.base.Presets[0].Fees) {
		t.Errorf("the topology does not carry the profile's limits, sizes and fees: %+v", topo)
	}
	owned := map[string]int{}
	for _, a := range topo.Assets {
		owned[partitions.Assets[a.AssetID]]++
		if a.PrefundedSellBase != "200" {
			t.Errorf("%s has a sell reserve of %s, want 200", a.AssetID, a.PrefundedSellBase)
		}
	}
	if want := map[string]int{"engine-1": 5, "engine-2": 5}; !reflect.DeepEqual(owned, want) {
		t.Errorf("the engines own %v assets, want %v", owned, want)
	}

	feedFiles, err := filepath.Glob(filepath.Join(dir, "feeds-*.json"))
	if err != nil || len(feedFiles) != 4 {
		t.Fatalf("%d feeds files (%v), want 4", len(feedFiles), err)
	}
	markets, seeds, phases := 0, map[uint64]bool{}, map[float64]bool{}
	for _, venue := range p.Input.Venues {
		got, err := marketdata.LoadFeeds(filepath.Join(dir, "feeds-"+venue+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, files.Feeds[venue]) {
			t.Errorf("%s: the loader reads other values than were rendered", venue)
		}
		for i, m := range got.Markets {
			markets++
			cfg := m.Synthetic
			seeds[cfg.Seed] = true
			phases[*cfg.Phase] = true
			if want := topo.Assets[i].Markets[venue]; m.AssetID != topo.Assets[i].AssetID || m.Instrument != want.Instrument {
				t.Errorf("%s market %d is %s %s, the topology has %s", venue, i, m.AssetID, m.Instrument, want.Instrument)
			}
			if cfg.Levels != 50 || cfg.Rate != 2 || cfg.Duplicate != 3600 || cfg.QuantityScale != 10 ||
				cfg.Opportunity.Open != 3 || cfg.Burst.Rate != p.Burst.UpdatesPerS[venue] || cfg.Burst.Open != 10 {
				t.Errorf("%s %s does not carry the profile's input: %+v", venue, m.Instrument, cfg)
			}
			cfg.Venue, cfg.Format, cfg.Symbol = m.Exchange, m.Format, m.Symbol
			if _, err := synthetic.New(cfg, nil, nil); err != nil {
				t.Errorf("%s %s: %v", venue, m.Instrument, err)
			}
		}
	}
	if markets != 40 || len(seeds) != 40 || len(phases) != 40 {
		t.Errorf("%d markets with %d different seeds and %d phases, want 40", markets, len(seeds), len(phases))
	}
}

// The functional run has a smaller input and is otherwise the same.
func TestForFunctional(t *testing.T) {
	full, err := Load(root, profileFile)
	if err != nil {
		t.Fatal(err)
	}
	p := full.ForFunctional()
	if full.Input.Assets != 10 || full.Input.Opportunity.Share != 0.3 {
		t.Errorf("the input of the other runs changed: %+v", full.Input)
	}
	files, err := p.Render(RunSteady, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := files.Write(t.TempDir()); err != nil { // the services' loaders accept them
		t.Error(err)
	}
	owned := map[string]int{}
	for _, engine := range files.Partitions.Assets {
		owned[engine]++
	}
	if want := map[string]int{"engine-1": 3, "engine-2": 2}; len(files.Topology.Assets) != 5 || !reflect.DeepEqual(owned, want) {
		t.Errorf("%d assets, the engines own %v, want 5 and %v", len(files.Topology.Assets), owned, want)
	}
	if len(files.Feeds) != 4 || !reflect.DeepEqual(files.Topology.Presets[0].Sizes, full.Presets.Sizes) {
		t.Errorf("%d venues with sizes %v, want all of the profile", len(files.Feeds), files.Topology.Presets[0].Sizes)
	}
	for v, venue := range p.Input.Venues {
		if n := len(files.Feeds[venue].Markets); n != 5 {
			t.Fatalf("%s has %d markets, want 5", venue, n)
		}
		for i, m := range files.Feeds[venue].Markets {
			// A quarter of an interval between the venues of an asset.
			quarters := 4 * (*m.Synthetic.Phase - *files.Feeds[p.Input.Venues[0]].Markets[i].Synthetic.Phase)
			if o := m.Synthetic.Opportunity; o.Assets != 5 || o.Open != 2 || m.Synthetic.Rate != 2 || math.Abs(quarters-float64(v)) > 1e-9 {
				t.Errorf("%s %s: %d of %d assets open, %d updates/s, %v quarters after the first venue",
					venue, m.Instrument, o.Open, o.Assets, m.Synthetic.Rate, quarters)
			}
		}
	}
}

func TestDuplicatesOffReachTheFeeds(t *testing.T) {
	p, err := loadEdited(t, "duplicate_every: 30m", "duplicate_every: 0s")
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.Render(RunSteady, 2)
	if err != nil {
		t.Fatal(err)
	}
	cfg := files.Feeds["binance"].Markets[0].Synthetic
	if cfg.Duplicate >= 0 || cfg.Burst != nil {
		t.Errorf("a steady run without duplicates has duplicate_every %d and burst %v", cfg.Duplicate, cfg.Burst)
	}
}
