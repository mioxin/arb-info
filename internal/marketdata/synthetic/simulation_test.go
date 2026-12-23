package synthetic_test

import (
	"context"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/topology"
)

// TestLoadFeedsStayInBounds runs the profile's 40 markets on a simulated
// clock. Every step must keep the true mid in its band and the true book at
// its depth. The books rebuilt from the wire are sampled: their depth is
// checked, and they are priced. For every size, the profile's share of the
// assets must be open, and in an open asset every venue pair.
//
// The normal suite simulates 30 minutes at 2 updates/s with few samples, to
// stay short under -race. ARB_TEST_LOAD_SIMULATION=26h simulates that long
// at 2 and 10 updates/s with a sample about every minute; run it without
// -race and with a longer -timeout.
func TestLoadFeedsStayInBounds(t *testing.T) {
	length, rates := 30*time.Minute, []int{2}
	// No divisor of the turn length, so that the samples do not all fall on
	// the moment when the open assets change.
	sampleEvery := 241 * time.Second
	if raw := os.Getenv("ARB_TEST_LOAD_SIMULATION"); raw != "" {
		var err error
		if length, err = time.ParseDuration(raw); err != nil {
			t.Fatal(err)
		}
		rates, sampleEvery = []int{2, 10}, 61*time.Second
	}
	profile, err := loadprofile.Load("../../..", "../../../qa/load/profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, rate := range rates {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			t.Parallel()
			files, err := profile.Render(loadprofile.RunSteady, rate)
			if err != nil {
				t.Fatal(err)
			}
			open := tally{}
			for _, size := range profile.Presets.Sizes {
				open[size] = new(openCount)
			}
			var g errgroup.Group
			for i := range files.Topology.Assets {
				g.Go(func() error {
					sim, err := newAssetSim(files, i, rate)
					if err != nil {
						return err
					}
					return sim.run(length, sampleEvery, open)
				})
			}
			if err := g.Wait(); err != nil {
				t.Fatal(err)
			}
			samples := float64(length/sampleEvery) * float64(len(files.Topology.Assets))
			const pairs = 6 // of four venues
			for size, n := range open {
				assetShare, pairShare := float64(n.assets.Load())/samples, float64(n.pairs.Load())/samples/pairs
				t.Logf("%v at %d/s, size %s: open share of assets %.4f, of pairs %.4f, %.0f samples",
					length, rate, size, assetShare, pairShare, samples)
				for _, share := range []float64{assetShare, pairShare} {
					if want := profile.Input.Opportunity.Share; math.Abs(share-want) > 0.02 {
						t.Errorf("size %s: open share %.4f, want %.2f +/- 0.02", size, share, want)
					}
				}
			}
		})
	}
}

// tally counts, per size, the samples of open assets and open venue pairs.
type tally map[string]*openCount

type openCount struct{ assets, pairs atomic.Int64 }

// assetSim is one asset on every venue: its feeds and the books rebuilt
// from what they write.
type assetSim struct {
	markets  []*marketSim
	interval time.Duration
	engines  []topology.Instance // one per venue pair and size
	now      time.Time
}

type marketSim struct {
	feed    *synthetic.Feed
	reducer archive.Reducer
	venue   string
	levels  int
	mid     int64 // centre, band and shift in cents
	band    int64
	shift   int64
}

func newAssetSim(files loadprofile.Files, asset, rate int) (*assetSim, error) {
	s := &assetSim{interval: time.Second / time.Duration(rate), now: time.Unix(1_800_000_000, 0)}
	clock := func() time.Time { return s.now }
	for _, venue := range files.Topology.Assets[asset].Venues {
		feeds := files.Feeds[venue]
		m := feeds.Markets[asset]
		cfg := m.Synthetic
		cfg.Venue, cfg.Format, cfg.Symbol = m.Exchange, m.Format, m.Symbol
		feed, err := synthetic.New(cfg, nil, clock)
		if err != nil {
			return nil, err
		}
		reducer, err := newReducer(feeds, m, feed.Epoch())
		if err != nil {
			return nil, err
		}
		market := &marketSim{
			feed: feed, reducer: reducer, venue: venue, levels: cfg.Levels, mid: cfg.MidCents,
			band: cfg.BandTicks * cfg.TickCents, shift: cfg.Opportunity.ShiftTicks * cfg.TickCents,
		}
		if err := market.apply(feed.Start()); err != nil {
			return nil, err
		}
		s.markets = append(s.markets, market)
	}
	var err error
	s.engines, err = files.Topology.InstancesFor(files.Topology.Assets[asset].AssetID, "sim", func() int64 { return s.now.UnixMilli() })
	return s, err
}

// run steps the markets in turn, evenly spaced within the interval, and
// adds what is open in each sample to the tally.
func (s *assetSim) run(length, sampleEvery time.Duration, open tally) error {
	gap := s.interval / time.Duration(len(s.markets))
	perSample := int(sampleEvery / s.interval)
	for n := 1; n <= int(length/s.interval); n++ {
		for _, m := range s.markets {
			s.now = s.now.Add(gap)
			if err := m.advance(); err != nil {
				return fmt.Errorf("%s at step %d: %w", m.venue, n, err)
			}
		}
		if n%perSample == 0 {
			if err := s.sample(open); err != nil {
				return fmt.Errorf("sample at step %d: %w", n, err)
			}
		}
	}
	return nil
}

func (m *marketSim) advance() error {
	for _, line := range m.feed.Step() {
		if err := m.apply(line); err != nil {
			return err
		}
	}
	walked := m.feed.Mid() - m.mid
	if inBand := func(d int64) bool { return -m.band <= d && d <= m.band }; !inBand(walked) && !inBand(walked-m.shift) {
		return fmt.Errorf("mid %d is outside the band around %d", m.feed.Mid(), m.mid)
	}
	if bids, asks := m.feed.Depth(); bids != m.levels || asks != m.levels {
		return fmt.Errorf("true book has %d bids and %d asks, want %d", bids, asks, m.levels)
	}
	m.feed.Forget()
	return nil
}

func (m *marketSim) apply(line []byte) error {
	record, err := m.reducer.Decode(line)
	if err != nil {
		return err
	}
	return m.reducer.Apply(record)
}

func (s *assetSim) sample(open tally) error {
	states := map[string]book.State{}
	for _, m := range s.markets {
		st := m.reducer.State()
		if st.Quality == book.QualityReady && (len(st.Bids) != m.levels || len(st.Asks) != m.levels) {
			return fmt.Errorf("%s book has %d bids and %d asks on the wire, want %d", m.venue, len(st.Bids), len(st.Asks), m.levels)
		}
		states[m.venue] = st
	}
	seen := map[string]bool{}
	for _, in := range s.engines {
		e, err := engine.New(in.Config)
		if err != nil {
			return err
		}
		if _, err := e.Apply(states[in.Venues[0]]); err != nil {
			return err
		}
		signals, err := e.Apply(states[in.Venues[1]])
		if err != nil {
			return err
		}
		if size := in.View.RequestedQuote; len(signals) > 0 {
			open[size].pairs.Add(1)
			if !seen[size] {
				seen[size] = true
				open[size].assets.Add(1)
			}
		}
	}
	return nil
}

// newReducer builds the reducer market-data uses for the market.
func newReducer(feeds marketdata.FeedsFile, m marketdata.MarketConfig, epoch string) (archive.Reducer, error) {
	if m.Format == "" {
		return archive.NewBinanceReducer(book.New(book.Config{
			Mode: feeds.Mode, Venue: m.Exchange, Instrument: m.Instrument,
			BaseAssetID: m.BaseAssetID, QuoteAssetID: m.QuoteAssetID,
			CatalogVersion: feeds.CatalogVersion, Epoch: epoch, MaxAgeMS: feeds.MaxAgeMS,
		})), nil
	}
	return formats.NewReducer(m.Format, l2.Config{
		Mode: feeds.Mode, Venue: m.Exchange, Symbol: m.Symbol, Instrument: m.Instrument,
		BaseAssetID: m.BaseAssetID, QuoteAssetID: m.QuoteAssetID,
		CatalogVersion: feeds.CatalogVersion, Epoch: epoch, MaxAgeMS: feeds.MaxAgeMS,
	})
}

// TestBurstStartsTogether runs one market of each venue as separate feeds
// that started at different moments, and counts what each sends per second.
func TestBurstStartsTogether(t *testing.T) {
	profile, err := loadprofile.Load("../../..", "../../../qa/load/profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const base = 2
	files, err := profile.Render(loadprofile.RunBurst, base)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		every := profile.Burst.Every
		start := time.Now().Truncate(every).Add(every) // the first whole burst
		ctx, cancel := context.WithDeadline(t.Context(), start.Add(profile.Burst.Duration+10*time.Second))
		defer cancel()
		var wg sync.WaitGroup
		perSecond := map[string]map[int64]int{}
		for i, venue := range slices.Sorted(maps.Keys(files.Feeds)) {
			m := files.Feeds[venue].Markets[0]
			cfg := m.Synthetic
			cfg.Venue, cfg.Format, cfg.Symbol = m.Exchange, m.Format, m.Symbol
			counts := map[int64]int{}
			perSecond[venue] = counts
			wg.Go(func() {
				time.Sleep(time.Duration(i) * 7_130 * time.Millisecond)
				feed, err := synthetic.New(cfg, nil, nil)
				if err != nil {
					t.Error(err)
					return
				}
				out := make(chan []byte)
				wg.Go(func() {
					defer close(out)
					if err := feed.Run(ctx, out); err != nil {
						t.Error(err)
					}
				})
				for range out {
					counts[time.Now().Unix()-start.Unix()]++
				}
			})
		}
		wg.Wait()
		length := int64(profile.Burst.Duration / time.Second)
		for venue, counts := range perSecond {
			want := profile.Burst.UpdatesPerS[venue]
			if before, after := counts[-1], counts[length+1]; before > base+1 || after > base+1 {
				t.Errorf("%s: %d records in the second before the burst and %d after it, want about %d", venue, before, after, base)
			}
			if counts[0] < want/2 {
				t.Errorf("%s: %d records in the first second of the burst, want most of %d", venue, counts[0], want)
			}
			if got := counts[1]; got < want-1 || got > want+1 {
				t.Errorf("%s: %d records per second in the burst, want %d", venue, got, want)
			}
		}
	})
}
