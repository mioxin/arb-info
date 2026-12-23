package loadprofile

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/partition"
	"github.com/mioxin/arb-info/internal/topology"
)

// Runs the profile can be rendered for. Ramp and overload steps are steady
// runs at their rate.
const (
	RunSteady = "steady"
	RunBurst  = "burst"
	RunSoak   = "soak"
)

// venueFormats names each venue's archive format and how it writes the
// symbol of BASE/QUOTE. The default format carries no symbol.
var venueFormats = map[string]struct{ format, separator string }{
	"binance": {},
	"bybit":   {synthetic.FormatBybit, ""},
	"okx":     {synthetic.FormatOKX, "-"},
	"bitget":  {synthetic.FormatBitget, ""},
}

// Files is the rendered configuration: one feeds file per venue, for one
// market-data process each, and the files the engines and the API share.
type Files struct {
	Feeds      map[string]marketdata.FeedsFile
	Topology   topology.Config
	Partitions partition.File
}

// Render expands the profile for one run. rate is the number of updates per
// second of every market, for a burst run the rate between the bursts. A
// soak takes it from the profile instead and rate must be 0.
func (p Profile) Render(run string, rate int) (Files, error) {
	if p.Label != "synthetic" {
		return Files{}, fmt.Errorf("render: only synthetic feeds exist, the profile is %s", p.Label)
	}
	switch run {
	case RunSteady, RunBurst:
	case RunSoak:
		switch {
		case p.Soak.UpdatesPerS == nil || p.Environment.Region == nil:
			return Files{}, errors.New("render: a soak needs soak.updates_per_s and environment.region in the profile")
		case rate != 0:
			return Files{}, errors.New("render: a soak takes its rate from the profile")
		}
		rate = *p.Soak.UpdatesPerS
	default:
		return Files{}, fmt.Errorf("render: unknown run %q, want %s, %s or %s", run, RunSteady, RunBurst, RunSoak)
	}
	if !validRate(rate) {
		return Files{}, fmt.Errorf("render: the rate is %d, want 1 to %d updates per second", rate, maxRate)
	}
	feeds, err := p.feeds(run == RunBurst, rate)
	if err != nil {
		return Files{}, err
	}
	return Files{Feeds: feeds, Topology: p.topology(), Partitions: p.partitions()}, nil
}

// candidates lists the base topology's assets that trade on every venue of
// the profile.
func (p Profile) candidates() []topology.Asset {
	var out []topology.Asset
	for _, a := range p.base.Assets {
		if !slices.ContainsFunc(p.Input.Venues, func(v string) bool { return !slices.Contains(a.Venues, v) }) {
			out = append(out, a)
		}
	}
	return out
}

func (p Profile) assets() []topology.Asset { return p.candidates()[:p.Input.Assets] }

// midAndTick returns the starting mid and the price tick in cents, the
// generator's unit. All markets must share the tick.
func (p Profile) midAndTick() (mid, tick int64, err error) {
	if mid, err = cents(p.Input.Mid); err != nil {
		return 0, 0, fmt.Errorf("input.mid: %w", err)
	}
	for _, a := range p.candidates() {
		for _, v := range p.Input.Venues {
			t, err := cents(a.Markets[v].PriceTick)
			if err != nil || (tick != 0 && t != tick) {
				return 0, 0, fmt.Errorf("%s: price ticks must be one whole number of cents", p.Input.Fees)
			}
			tick = t
		}
	}
	if tick == 0 || mid%tick != 0 {
		return 0, 0, errors.New("input.mid is not on a price tick")
	}
	return mid, tick, nil
}

func (p Profile) feeds(burst bool, rate int) (map[string]marketdata.FeedsFile, error) {
	in := p.Input
	mid, tick, err := p.midAndTick()
	if err != nil {
		return nil, err
	}
	// The feeds count records, so duplicates come more often in a burst.
	duplicate := -1 // never
	if in.Faults.DuplicateEvery > 0 {
		duplicate = int(in.Faults.DuplicateEvery.Seconds() * float64(rate))
	}
	assets := p.assets()
	markets := len(assets) * len(in.Venues)
	out := map[string]marketdata.FeedsFile{}
	for v, venue := range in.Venues {
		file := marketdata.FeedsFile{Mode: p.Label, CatalogVersion: p.base.CatalogVersion, MaxAgeMS: in.MaxAgeMS}
		for i, a := range assets {
			n := v*len(assets) + i
			// The steps of all markets are spread evenly over one period.
			// Two venues of an asset are then a whole number of quarters
			// apart (of four venues), never at the leg limit by jitter.
			phase := float64(n) / float64(markets)
			cfg := synthetic.Config{
				Phase: &phase,
				Seed:  in.Seed + uint64(n), Rate: rate, MidCents: mid, TickCents: tick, Levels: in.DepthLevels,
				Reconnect:     synthetic.Dur{Duration: spread(in.Faults.ReconnectEvery, n, markets)},
				SyncFor:       synthetic.Dur{Duration: in.Faults.SyncFor},
				Gap:           synthetic.Dur{Duration: spread(in.Faults.GapEvery, n, markets)},
				Duplicate:     duplicate,
				BandTicks:     in.BandTicks,
				QuantityScale: in.QuantityScale,
				Opportunity: &synthetic.Opportunity{
					Assets: len(assets), Open: p.openAssets(in.Opportunity.Share),
					// The seed decides which assets start.
					Index:       int((in.Seed%uint64(len(assets)) + uint64(i)) % uint64(len(assets))),
					RotateEvery: synthetic.Dur{Duration: in.Opportunity.RotateEvery},
					ShiftTicks:  int64(v) * in.Opportunity.GapTicks,
				},
			}
			if burst {
				cfg.Burst = &synthetic.Burst{
					Rate: p.Burst.UpdatesPerS[venue], Open: p.openAssets(p.Burst.Share),
					Duration: synthetic.Dur{Duration: p.Burst.Duration}, Every: synthetic.Dur{Duration: p.Burst.Every},
				}
			}
			m := a.Markets[venue]
			market := marketdata.MarketConfig{
				Exchange: venue, Instrument: m.Instrument, AssetID: a.AssetID,
				BaseAssetID: m.BaseAssetID, QuoteAssetID: m.QuoteAssetID, Synthetic: cfg,
			}
			if f := venueFormats[venue]; f.format != "" {
				market.Format, market.Symbol = f.format, strings.ReplaceAll(m.Instrument, "/", f.separator)
			}
			file.Markets = append(file.Markets, market)
		}
		out[venue] = file
	}
	return out, nil
}

// spread places the period of market n of total evenly within 10 % around
// d, so that the markets do not fail at the same moment.
func spread(d time.Duration, n, total int) time.Duration {
	return (d*9/10 + d/5*time.Duration(n)/time.Duration(total-1)).Round(time.Millisecond)
}

// topology is the base topology with the profile's assets, sizes, limits
// and sell reserve.
func (p Profile) topology() topology.Config {
	c := p.base
	c.MaxAgeMS, c.MaxLegDifferenceMS = p.Input.MaxAgeMS, p.Input.MaxLegDiffMS
	c.Assets, c.Presets = nil, nil
	for _, a := range p.assets() {
		markets := map[string]engine.Market{}
		for _, v := range p.Input.Venues {
			markets[v] = a.Markets[v]
		}
		a.Venues, a.Markets, a.PrefundedSellBase = p.Input.Venues, markets, p.Input.SellReserve
		c.Assets = append(c.Assets, a)
	}
	for i := range p.Presets.Count {
		preset := p.base.Presets[0]
		preset.Version = fmt.Sprintf("load-preset-%d", i+1)
		preset.Sizes = p.Presets.Sizes
		c.Presets = append(c.Presets, preset)
	}
	c.Default = topology.View{PresetVersion: c.Presets[0].Version, RequestedQuote: c.Presets[0].Sizes[0]}
	return c
}

// partitions deals the assets out to the engines in turn; the first one
// also hosts the consumers.
func (p Profile) partitions() partition.File {
	f := partition.File{Consumers: EngineName(0), Assets: map[string]string{}}
	for i, a := range p.assets() {
		f.Assets[a.AssetID] = EngineName(i % p.Engines)
	}
	return f
}

// EngineName is the instance name of an engine, counted from 0.
func EngineName(i int) string { return fmt.Sprintf("engine-%d", i+1) }

// Write stores the files in dir as feeds-<venue>.json, topology.json and
// partitions.json, and reads them back with the loaders of the services.
func (f Files) Write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	topologyFile, partitionsFile := filepath.Join(dir, "topology.json"), filepath.Join(dir, "partitions.json")
	if err := errors.Join(writeJSON(topologyFile, f.Topology), writeJSON(partitionsFile, f.Partitions)); err != nil {
		return err
	}
	loaded, err := topology.Load(topologyFile)
	if err != nil {
		return err
	}
	partitions, err := partition.LoadFile(partitionsFile)
	if err != nil {
		return err
	}
	var ids []string
	for _, a := range loaded.Assets {
		ids = append(ids, a.AssetID)
	}
	if err := partitions.Covers(ids); err != nil {
		return err
	}
	for venue, feeds := range f.Feeds {
		path := filepath.Join(dir, "feeds-"+venue+".json")
		if err := writeJSON(path, feeds); err != nil {
			return err
		}
		if _, err := marketdata.LoadFeeds(path); err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

// cents converts a decimal price into whole cents.
func cents(s string) (int64, error) {
	r, err := decimal(s)
	if err != nil {
		return 0, err
	}
	r.Mul(r, big.NewRat(100, 1))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, fmt.Errorf("%q is not a whole number of cents", s)
	}
	return r.Num().Int64(), nil
}
