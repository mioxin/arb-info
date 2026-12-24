package engine

import (
	"math/rand/v2"
	"reflect"
	"strconv"
	"testing"

	"github.com/mioxin/arb-info/internal/book"
)

func testConfig(clock func() int64) Config {
	return Config{
		Epoch:                "engine-1",
		Mode:                 "synthetic",
		ModelVersion:         "prefunded-1",
		PresetVersion:        "demo-preset-1",
		CatalogVersion:       1,
		Venues:               []string{"binance", "bybit"},
		RequestedQuote:       "100.10",
		ExecutionBufferQuote: "0",
		RebalancingQuote:     "0",
		MaxAgeMS:             500,
		MaxLegDifferenceMS:   200,
		Markets: map[string]Market{
			"binance": {
				Instrument: "BTC/USDT", BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
				PriceTick: "0.01", QuantityStep: "0.00001", MinQuantity: "0.00001", MinNotional: "5",
			},
			"bybit": {
				Instrument: "BTC/USDT", BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
				PriceTick: "0.1", QuantityStep: "0.000001", MinQuantity: "0.000001", MinNotional: "5",
			},
		},
		Fees: map[string]VenueFees{
			"binance": {
				Buy:  Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: "quote"},
				Sell: Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: "quote"},
			},
			"bybit": {
				Buy:  Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: "quote"},
				Sell: Fee{RateFraction: "0.001", AssetID: "synthetic:USDT", Settlement: "quote"},
			},
		},
		Clock: clock,
	}
}

func binanceState(version int64, src int64, asks []book.Level) book.State {
	return book.State{
		Type: "book.state.v1", Mode: "synthetic", Venue: "binance", Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1,
		Epoch: "binance-book-1", BookVersion: version,
		SourceTimeMS: &src, ReceivedAtMS: src + 10, Quality: book.QualityReady,
		Bids: []book.Level{{Price: "99", Quantity: "1"}},
		Asks: asks,
	}
}

func bybitState(version int64, src int64, bids []book.Level) book.State {
	return book.State{
		Type: "book.state.v1", Mode: "synthetic", Venue: "bybit", Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1,
		Epoch: "bybit-book-1", BookVersion: version,
		SourceTimeMS: &src, ReceivedAtMS: src + 10, Quality: book.QualityReady,
		Bids: bids,
		Asks: []book.Level{{Price: "103", Quantity: "1"}},
	}
}

func TestEpisodeLifecycleAppearRecomputeWithdrawNewEpisode(t *testing.T) {
	now := int64(900)
	eng, err := New(testConfig(func() int64 { return now }))
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	goldenAsks := []book.Level{{Price: "100", Quantity: "1"}, {Price: "101", Quantity: "1"}}
	goldenBids := []book.Level{{Price: "102", Quantity: "2"}}

	now = 1000
	muts, err := eng.Apply(binanceState(1, 1000, goldenAsks))
	if err != nil {
		t.Fatalf("apply binance: %v", err)
	}
	if len(muts) != 0 {
		t.Fatalf("one book alone must not signal: %+v", muts)
	}

	now = 1020
	muts, err = eng.Apply(bybitState(1, 1020, goldenBids))
	if err != nil {
		t.Fatalf("apply bybit: %v", err)
	}
	if len(muts) != 1 {
		t.Fatalf("mutations %d want exactly the forward upsert (reverse is negative): %+v", len(muts), muts)
	}
	up, ok := muts[0].(Upsert)
	if !ok {
		t.Fatalf("want upsert, got %T", muts[0])
	}
	s := up.Signal
	if s.EpisodeID != "binance-buy-bybit-sell-1020-1" || s.Revision != 1 {
		t.Fatalf("episode %q revision %d", s.EpisodeID, s.Revision)
	}
	if s.NetProfitQuote != "1.798" {
		t.Fatalf("net_profit_quote %q want 1.798 (golden reference)", s.NetProfitQuote)
	}
	if s.ReturnDenominatorQuote != "100.1" {
		t.Fatalf("return_denominator_quote %q want 100.1", s.ReturnDenominatorQuote)
	}
	if s.ReturnOnPurchaseCostPct != "1.7962038" {
		t.Fatalf("return pct %q want 1.7962038", s.ReturnOnPurchaseCostPct)
	}
	if s.ExpiresAtMS != 1500 {
		t.Fatalf("expires_at_ms %d want min(1000,1020)+500=1500", s.ExpiresAtMS)
	}
	if s.FirstSeenMS != 1020 || s.LastSeenMS != 1020 || s.CalculatedAtMS != 1020 {
		t.Fatalf("times first=%d last=%d calc=%d want 1020", s.FirstSeenMS, s.LastSeenMS, s.CalculatedAtMS)
	}
	if s.Prefunded.BuyQuote.Amount != "100.1" || s.Prefunded.SellBase.Amount != "1" {
		t.Fatalf("prefunded %+v", s.Prefunded)
	}
	if s.Buy.Venue != "binance" || s.Buy.Quality != book.QualityReady || s.Buy.Levels[0].Price != "100" {
		t.Fatalf("buy leg %+v", s.Buy)
	}
	if s.Sell.Venue != "bybit" || s.Sell.Fee.Amount != "0.102" {
		t.Fatalf("sell leg fee %+v", s.Sell.Fee)
	}
	if s.Status != "active" || s.Strategy != "spot_spot_prefunded" || s.Fill != "full" {
		t.Fatalf("status/strategy/fill: %q %q %q", s.Status, s.Strategy, s.Fill)
	}

	// The sell side collapses below the buy cost: the episode withdraws.
	now = 1030
	muts, err = eng.Apply(bybitState(2, 1030, []book.Level{{Price: "99.4", Quantity: "2"}}))
	if err != nil {
		t.Fatalf("apply collapse: %v", err)
	}
	if len(muts) != 1 {
		t.Fatalf("collapse mutations %d want 1", len(muts))
	}
	wd, ok := muts[0].(Withdrawal)
	if !ok {
		t.Fatalf("want withdrawal, got %T", muts[0])
	}
	if wd.EpisodeID != "binance-buy-bybit-sell-1020-1" || wd.Revision != 2 || wd.Reason != ReasonNoOpportunity {
		t.Fatalf("withdrawal %+v", wd)
	}
	if wd.WithdrawnAtMS != 1030 || wd.ExpiresAtMS != 1500 {
		t.Fatalf("withdrawal times %+v", wd)
	}

	// The opportunity returns: a new episode with a fresh id and revision 1.
	now = 1100
	muts, err = eng.Apply(bybitState(3, 1100, goldenBids))
	if err != nil {
		t.Fatalf("apply return: %v", err)
	}
	if len(muts) != 1 {
		t.Fatalf("return mutations %d want 1", len(muts))
	}
	up2, ok := muts[0].(Upsert)
	if !ok {
		t.Fatalf("want upsert, got %T", muts[0])
	}
	if up2.Signal.EpisodeID != "binance-buy-bybit-sell-1100-2" || up2.Signal.Revision != 1 {
		t.Fatalf("new episode %q revision %d", up2.Signal.EpisodeID, up2.Signal.Revision)
	}
	if up2.Signal.FirstSeenMS != 1100 || up2.Signal.ExpiresAtMS != 1500 {
		t.Fatalf("new episode times first=%d expires=%d", up2.Signal.FirstSeenMS, up2.Signal.ExpiresAtMS)
	}

	// Silence: the clock alone passes the older book's boundary.
	wdSweep := eng.Sweep(1500)
	if len(wdSweep) != 0 {
		t.Fatalf("fresh through the boundary inclusive, got %+v", wdSweep)
	}
	wdSweep = eng.Sweep(1501)
	if len(wdSweep) != 1 {
		t.Fatalf("sweep mutations %d want 1", len(wdSweep))
	}
	wd2, ok := wdSweep[0].(Withdrawal)
	if !ok {
		t.Fatalf("want withdrawal, got %T", wdSweep[0])
	}
	if wd2.Reason != ReasonStaleBook || wd2.WithdrawnAtMS != 1501 || wd2.ExpiresAtMS != 1500 || wd2.Revision != 2 {
		t.Fatalf("stale withdrawal %+v", wd2)
	}
	if wd2.EpisodeID != "binance-buy-bybit-sell-1100-2" {
		t.Fatalf("stale withdrawal episode %q", wd2.EpisodeID)
	}
}

func TestLegTimeDifferenceBlocksBeforeEpisode(t *testing.T) {
	now := int64(1000)
	eng, err := New(testConfig(func() int64 { return now }))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if _, err := eng.Apply(binanceState(1, 1000, []book.Level{{Price: "100", Quantity: "1"}})); err != nil {
		t.Fatalf("apply binance: %v", err)
	}
	now = 1301
	src := int64(1300)
	muts, err := eng.Apply(bybitState(1, 1300, []book.Level{{Price: "102", Quantity: "2"}}))
	if err != nil {
		t.Fatalf("apply bybit: %v", err)
	}
	_ = src
	if len(muts) != 0 {
		t.Fatalf("books 300ms apart must not signal: %+v", muts)
	}
	// Once the buy book catches up in time, the pair becomes usable.
	now = 1310
	if _, err := eng.Apply(binanceState(2, 1310, []book.Level{{Price: "100", Quantity: "1"}})); err != nil {
		t.Fatalf("apply binance catch-up: %v", err)
	}
}

func TestInvalidBookWithdrawsActiveEpisode(t *testing.T) {
	now := int64(1020)
	eng, err := New(testConfig(func() int64 { return now }))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if _, err := eng.Apply(binanceState(1, 1000, []book.Level{{Price: "100", Quantity: "1"}})); err != nil {
		t.Fatalf("apply binance: %v", err)
	}
	if _, err := eng.Apply(bybitState(1, 1020, []book.Level{{Price: "102", Quantity: "2"}})); err != nil {
		t.Fatalf("apply bybit: %v", err)
	}
	now = 1030
	broken := bybitState(2, 1030, nil)
	broken.Quality = book.QualityInvalid
	broken.Reason = book.ReasonInvalidBook
	muts, err := eng.Apply(broken)
	if err != nil {
		t.Fatalf("apply broken: %v", err)
	}
	if len(muts) != 1 {
		t.Fatalf("broken-book mutations %d want 1", len(muts))
	}
	wd, ok := muts[0].(Withdrawal)
	if !ok || wd.Reason != ReasonInvalidBook {
		t.Fatalf("want invalid_book withdrawal, got %+v", muts[0])
	}
}

// TestBookEpochAloneChangesNoResult feeds the same books twice, once with the
// epoch changing at random. The host relies on this: it merges ready states
// across a change of epoch.
func TestBookEpochAloneChangesNoResult(t *testing.T) {
	run := func(seed uint64, epochs bool) (out []Mutation, upserts, withdrawals int) {
		now := int64(1000)
		eng, err := New(testConfig(func() int64 { return now }))
		if err != nil {
			t.Fatal(err)
		}
		rnd := rand.New(rand.NewPCG(seed, 87))
		epoch := "e0"
		for version := int64(1); version <= 100; version++ {
			now += rnd.Int64N(200)
			price := strconv.Itoa(100 + rnd.IntN(4))
			st := binanceState(version, now, []book.Level{{Price: price, Quantity: "2"}})
			if rnd.IntN(2) == 0 {
				st = bybitState(version, now, []book.Level{{Price: price, Quantity: "2"}})
			}
			if rnd.IntN(8) == 0 {
				st.Quality, st.Reason = book.QualityInvalid, book.ReasonInvalidBook
			}
			if change := rnd.IntN(4) == 0; change && epochs {
				epoch = "e" + strconv.FormatInt(version, 10)
			}
			st.Epoch = epoch
			muts, err := eng.Apply(st)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range append(muts, eng.Sweep(now)...) {
				if up, ok := m.(Upsert); ok {
					up.Signal.Buy.BookEpoch, up.Signal.Sell.BookEpoch = "", ""
					m = up
					upserts++
				} else {
					withdrawals++
				}
				out = append(out, m)
			}
		}
		return out, upserts, withdrawals
	}
	var upserts, withdrawals int
	for seed := range uint64(20) {
		same, u, w := run(seed, false)
		changing, _, _ := run(seed, true)
		if !reflect.DeepEqual(same, changing) {
			t.Fatalf("seed %d: the epoch changed the result", seed)
		}
		upserts, withdrawals = upserts+u, withdrawals+w
	}
	if upserts < 100 || withdrawals < 100 {
		t.Fatalf("only %d upserts and %d withdrawals compared", upserts, withdrawals)
	}
}

func TestUnknownVenueAndIdentityMismatchAreErrors(t *testing.T) {
	eng, err := New(testConfig(func() int64 { return 1000 }))
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	unknown := binanceState(1, 1000, []book.Level{{Price: "100", Quantity: "1"}})
	unknown.Venue = "okx"
	if _, err := eng.Apply(unknown); err == nil {
		t.Fatal("unknown venue must be an error")
	}
	mismatch := binanceState(1, 1000, []book.Level{{Price: "100", Quantity: "1"}})
	mismatch.BaseAssetID = "synthetic:ETH"
	if _, err := eng.Apply(mismatch); err == nil {
		t.Fatal("asset identity mismatch must be an error")
	}
}

func TestNewRejectsBadConfigurations(t *testing.T) {
	clock := func() int64 { return 0 }
	base := testConfig(clock)
	cases := []struct {
		name string
		fix  func(*Config)
	}{
		{"no epoch", func(c *Config) { c.Epoch = "" }},
		{"no preset", func(c *Config) { c.PresetVersion = "" }},
		{"one venue", func(c *Config) { c.Venues = []string{"binance"} }},
		{"duplicate venue", func(c *Config) { c.Venues = []string{"binance", "binance"} }},
		{"missing fees", func(c *Config) { delete(c.Fees, "bybit") }},
		{"missing market", func(c *Config) { delete(c.Markets, "bybit") }},
		{"no clock", func(c *Config) { c.Clock = nil }},
		{"zero max age", func(c *Config) { c.MaxAgeMS = 0 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := base
			c.fix(&cfg)
			if _, err := New(cfg); err == nil {
				t.Fatal("config must be rejected")
			}
		})
	}
}

func TestRefreshRepublishesActiveEpisodeAsNextRevision(t *testing.T) {
	now := int64(1000)
	cfg := testConfig(func() int64 { return now })
	cfg.EpisodePrefix = "e1.synthetic_BTC.demo-preset-1.100.1"
	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if _, err := eng.Apply(binanceState(1, 1000, []book.Level{{Price: "100", Quantity: "1"}})); err != nil {
		t.Fatalf("apply binance: %v", err)
	}
	muts, err := eng.Apply(bybitState(1, 1000, []book.Level{{Price: "102", Quantity: "2"}}))
	if err != nil || len(muts) != 1 {
		t.Fatalf("apply bybit: %v, %d mutations", err, len(muts))
	}
	first := muts[0].(Upsert).Signal
	if want := cfg.EpisodePrefix + "-"; len(first.EpisodeID) <= len(want) || first.EpisodeID[:len(want)] != want {
		t.Fatalf("episode id %q lacks prefix %q", first.EpisodeID, want)
	}

	now = 1100
	muts, err = eng.Refresh()
	if err != nil || len(muts) != 1 {
		t.Fatalf("refresh: %v, %d mutations", err, len(muts))
	}
	again := muts[0].(Upsert).Signal
	if again.EpisodeID != first.EpisodeID || again.Revision != first.Revision+1 || again.LastSeenMS != 1100 {
		t.Fatalf("refresh = %s rev %d seen %d; want %s rev %d seen 1100",
			again.EpisodeID, again.Revision, again.LastSeenMS, first.EpisodeID, first.Revision+1)
	}

	now = 2000 // past max_age: refresh withdraws instead of republishing
	muts, err = eng.Refresh()
	if err != nil || len(muts) != 1 {
		t.Fatalf("stale refresh: %v, %d mutations", err, len(muts))
	}
	if w, ok := muts[0].(Withdrawal); !ok || w.Reason != ReasonStaleBook {
		t.Fatalf("stale refresh = %#v, want stale withdrawal", muts[0])
	}
}
