// Package engine combines the two admitted venue books of one asset into
// pre-funded spot opportunity episodes. The core is deterministic and
// single-goroutine: Apply consumes a normalized book.state.v1, Sweep
// advances time-based decay, and both emit the signal.upsert.v1 /
// signal.withdraw.v1 mutations of the v1 event contract. The clock is
// injected so tests and the replay stand drive virtual time.
package engine

import (
	"fmt"
	"sort"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/pricing"
)

// maxCounter is the largest integer the v1 contracts allow on the wire.
const maxCounter = int64(9007199254740991)

// Withdrawal reasons from the v1 event contract.
const (
	ReasonStaleBook         = "stale_book"
	ReasonInvalidBook       = "invalid_book"
	ReasonNoOpportunity     = "no_opportunity"
	ReasonMarketUnavailable = "market_unavailable"
)

// Mutation is one engine output event.
type Mutation interface {
	mutationType() string
}

// Upsert is a signal.upsert.v1 event.
type Upsert struct {
	Type   string `json:"type"`
	Epoch  string `json:"epoch"`
	Signal Signal `json:"signal"`
}

func (Upsert) mutationType() string { return "signal.upsert.v1" }

// Withdrawal is a signal.withdraw.v1 event. Revision continues the
// episode's revision sequence one past the last upsert.
type Withdrawal struct {
	Type          string `json:"type"`
	Epoch         string `json:"epoch"`
	EpisodeID     string `json:"episode_id"`
	Revision      int64  `json:"revision"`
	WithdrawnAtMS int64  `json:"withdrawn_at_ms"`
	ExpiresAtMS   int64  `json:"expires_at_ms"`
	Reason        string `json:"reason"`
}

func (Withdrawal) mutationType() string { return "signal.withdraw.v1" }

// Fee is one leg's fee schedule from the preset.
type Fee struct {
	RateFraction string `json:"rate_fraction"`
	AssetID      string `json:"asset_id"`
	Settlement   string `json:"settlement"`
	QuoteRate    string `json:"quote_rate,omitempty"`
}

// VenueFees binds the buy and sell fee schedules of one venue.
type VenueFees struct {
	Buy  Fee `json:"buy"`
	Sell Fee `json:"sell"`
}

// Market is one venue's instrument rules from the catalog snapshot.
type Market struct {
	Instrument   string `json:"instrument"`
	BaseAssetID  string `json:"base_asset_id"`
	QuoteAssetID string `json:"quote_asset_id"`
	PriceTick    string `json:"price_tick"`
	QuantityStep string `json:"quantity_step"`
	MinQuantity  string `json:"min_quantity"`
	MinNotional  string `json:"min_notional"`
}

// Config binds the preset, the market rules and the clocks. Venues holds
// exactly two admitted venues; the pair is evaluated in both directions in
// the listed order. Clock returns the engine's current millisecond
// counter and is the only time source. EpisodePrefix, when set, is
// prepended to every episode ID; hosts running several engines (presets,
// sizes, restarts) set it to keep episode IDs unique system-wide.
type Config struct {
	Epoch                string               `json:"epoch"`
	EpisodePrefix        string               `json:"episode_prefix,omitempty"`
	Mode                 string               `json:"mode"`
	ModelVersion         string               `json:"model_version"`
	PresetVersion        string               `json:"preset_version"`
	CatalogVersion       int64                `json:"catalog_version"`
	Venues               []string             `json:"venues"`
	Markets              map[string]Market    `json:"markets"`
	Fees                 map[string]VenueFees `json:"fees"`
	RequestedQuote       string               `json:"requested_quote"`
	ExecutionBufferQuote string               `json:"execution_buffer_quote"`
	RebalancingQuote     string               `json:"rebalancing_quote"`
	PrefundedSellBase    string               `json:"prefunded_sell_base"`
	MaxAgeMS             int64                `json:"max_age_ms"`
	MaxLegDifferenceMS   int64                `json:"max_leg_difference_ms"`
	Clock                func() int64         `json:"-"`
}

type direction struct {
	buyVenue  string
	sellVenue string
}

func (d direction) key() string {
	return d.buyVenue + "-buy-" + d.sellVenue + "-sell"
}

type episode struct {
	id        string
	revision  int64
	firstSeen int64
	expiresAt int64
}

// Engine holds the latest book state per venue and the active episode per
// direction.
type Engine struct {
	cfg            Config
	books          map[string]book.State
	episodes       map[direction]*episode
	dirs           []direction
	episodeCounter int64
}

// New validates the configuration and returns an Engine with no books.
func New(cfg Config) (*Engine, error) {
	switch {
	case cfg.Epoch == "":
		return nil, fmt.Errorf("engine: epoch is required")
	case cfg.ModelVersion == "":
		return nil, fmt.Errorf("engine: model_version is required")
	case cfg.PresetVersion == "":
		return nil, fmt.Errorf("engine: preset_version is required")
	case len(cfg.Venues) != 2:
		return nil, fmt.Errorf("engine: exactly two venues are required")
	case cfg.Clock == nil:
		return nil, fmt.Errorf("engine: clock is required")
	case cfg.MaxAgeMS <= 0 || cfg.MaxAgeMS > maxCounter:
		return nil, fmt.Errorf("engine: max_age_ms must be a positive counter")
	case cfg.MaxLegDifferenceMS < 0 || cfg.MaxLegDifferenceMS > maxCounter:
		return nil, fmt.Errorf("engine: max_leg_difference_ms must be a counter")
	}
	seen := map[string]bool{}
	for _, v := range cfg.Venues {
		if v == "" {
			return nil, fmt.Errorf("engine: venue id is required")
		}
		if seen[v] {
			return nil, fmt.Errorf("engine: venue %q listed twice", v)
		}
		seen[v] = true
		if _, ok := cfg.Markets[v]; !ok {
			return nil, fmt.Errorf("engine: no market rules for venue %q", v)
		}
		if _, ok := cfg.Fees[v]; !ok {
			return nil, fmt.Errorf("engine: no fee schedule for venue %q", v)
		}
	}
	return &Engine{
		cfg:      cfg,
		books:    map[string]book.State{},
		episodes: map[direction]*episode{},
		dirs: []direction{
			{buyVenue: cfg.Venues[0], sellVenue: cfg.Venues[1]},
			{buyVenue: cfg.Venues[1], sellVenue: cfg.Venues[0]},
		},
	}, nil
}

// Apply stores one normalized book state and evaluates both directions at
// the engine clock's current time.
func (e *Engine) Apply(st book.State) ([]Mutation, error) {
	mkt, ok := e.cfg.Markets[st.Venue]
	if !ok {
		return nil, fmt.Errorf("engine: no market rules for venue %q", st.Venue)
	}
	if st.BaseAssetID != mkt.BaseAssetID || st.QuoteAssetID != mkt.QuoteAssetID {
		return nil, fmt.Errorf("engine: venue %q book trades %s/%s, catalog says %s/%s",
			st.Venue, st.BaseAssetID, st.QuoteAssetID, mkt.BaseAssetID, mkt.QuoteAssetID)
	}
	if e.Holds(st) {
		return nil, nil
	}
	e.books[st.Venue] = st
	return e.evaluate(e.cfg.Clock())
}

// Holds reports whether st is the state the engine already has for its
// venue. A re-announced state (same epoch and book_version) carries nothing
// new: market-data republishes quiet books unchanged, and evaluating it
// again would only bump every active signal's revision.
func (e *Engine) Holds(st book.State) bool {
	last, ok := e.books[st.Venue]
	return ok && last.Epoch == st.Epoch && last.BookVersion == st.BookVersion
}

// Refresh re-evaluates every direction at the engine clock's current time
// without new book input. Active opportunities are republished as new
// revisions, so a projection that lost its state converges without a
// replay of the stream.
func (e *Engine) Refresh() ([]Mutation, error) {
	return e.evaluate(e.cfg.Clock())
}

// Sweep withdraws episodes whose books decayed with time alone: no tick,
// no book event, only the clock passing the freshness boundary.
func (e *Engine) Sweep(nowMS int64) []Mutation {
	var out []Mutation
	keys := make([]direction, 0, len(e.episodes))
	for d := range e.episodes {
		keys = append(keys, d)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].key() < keys[j].key() })
	for _, d := range keys {
		reason, blocked := e.blockedReason(d, nowMS)
		if !blocked {
			continue
		}
		out = append(out, e.withdraw(d, withdrawReason(reason), nowMS))
	}
	return out
}

// withdrawReason folds the internal syncing cause into the contract
// vocabulary: a venue that stopped providing data leaves an invalid pair.
func withdrawReason(reason string) string {
	if reason == ReasonMarketUnavailable {
		return ReasonInvalidBook
	}
	return reason
}

// blockedReason reports whether the direction's inputs are usable at nowMS
// and, when they are not, the contract withdrawal reason.
func (e *Engine) blockedReason(d direction, nowMS int64) (string, bool) {
	buySt, sellSt := e.books[d.buyVenue], e.books[d.sellVenue]
	if buySt.Quality != book.QualityReady || sellSt.Quality != book.QualityReady {
		if buySt.Quality != book.QualityReady && buySt.Reason == book.ReasonSyncing {
			return ReasonMarketUnavailable, true
		}
		if sellSt.Quality != book.QualityReady && sellSt.Reason == book.ReasonSyncing {
			return ReasonMarketUnavailable, true
		}
		return ReasonInvalidBook, true
	}
	buySrc, sellSrc := sourceTime(buySt), sourceTime(sellSt)
	switch {
	case nowMS-buySrc > e.cfg.MaxAgeMS || nowMS-sellSrc > e.cfg.MaxAgeMS:
		return ReasonStaleBook, true
	case abs64(buySrc-sellSrc) > e.cfg.MaxLegDifferenceMS:
		return ReasonStaleBook, true
	}
	return "", false
}

// evaluate prices both directions in configuration order.
func (e *Engine) evaluate(nowMS int64) ([]Mutation, error) {
	var out []Mutation
	for _, d := range e.dirs {
		if _, ok := e.books[d.buyVenue]; !ok {
			continue
		}
		if _, ok := e.books[d.sellVenue]; !ok {
			continue
		}
		reason, blocked := e.blockedReason(d, nowMS)
		if blocked {
			if _, ok := e.episodes[d]; ok {
				out = append(out, e.withdraw(d, withdrawReason(reason), nowMS))
			}
			continue
		}
		res, err := pricing.Execute(e.request(d))
		if err != nil {
			return nil, fmt.Errorf("engine: direction %s: %w", d.key(), err)
		}
		if !res.Positive || !res.Eligible {
			if _, ok := e.episodes[d]; ok {
				out = append(out, e.withdraw(d, ReasonNoOpportunity, nowMS))
			}
			continue
		}
		up, err := e.upsert(d, res, nowMS)
		if err != nil {
			return nil, err
		}
		out = append(out, up)
	}
	return out, nil
}

// request builds the priced route for one direction from the current
// book states, the catalog rules and the preset fees.
func (e *Engine) request(d direction) pricing.Request {
	buySt, sellSt := e.books[d.buyVenue], e.books[d.sellVenue]
	buyMkt, sellMkt := e.cfg.Markets[d.buyVenue], e.cfg.Markets[d.sellVenue]
	buyFee, sellFee := e.cfg.Fees[d.buyVenue].Buy, e.cfg.Fees[d.sellVenue].Sell
	return pricing.Request{
		Route: pricing.Route{
			Strategy: pricing.StrategyPrefunded,
			Scenario: pricing.ScenarioTakerTaker,
			Buy:      pricingLeg(buySt, buyMkt, buySt.Asks),
			Sell:     pricingLeg(sellSt, sellMkt, sellSt.Bids),
			BuyFee:   pricingFee(buyFee),
			SellFee:  pricingFee(sellFee),
		},
		PresetVersion:        e.cfg.PresetVersion,
		RequestedQuote:       e.cfg.RequestedQuote,
		ExecutionBufferQuote: e.cfg.ExecutionBufferQuote,
		RebalancingQuote:     e.cfg.RebalancingQuote,
		PrefundedSellBase:    e.cfg.PrefundedSellBase,
	}
}

func pricingLeg(st book.State, mkt Market, levels []book.Level) pricing.Leg {
	out := make([]pricing.Level, 0, len(levels))
	for _, l := range levels {
		out = append(out, pricing.Level{Price: l.Price, Quantity: l.Quantity})
	}
	return pricing.Leg{
		Venue:        st.Venue,
		Instrument:   mkt.Instrument,
		BaseAssetID:  st.BaseAssetID,
		QuoteAssetID: st.QuoteAssetID,
		BookEpoch:    st.Epoch,
		BookVersion:  st.BookVersion,
		SourceTimeMS: sourceTime(st),
		ReceivedAtMS: st.ReceivedAtMS,
		PriceTick:    mkt.PriceTick,
		QuantityStep: mkt.QuantityStep,
		MinQuantity:  mkt.MinQuantity,
		MinNotional:  mkt.MinNotional,
		Levels:       out,
	}
}

func pricingFee(f Fee) pricing.Fee {
	return pricing.Fee{
		RateFraction: f.RateFraction,
		AssetID:      f.AssetID,
		Settlement:   f.Settlement,
		QuoteRate:    f.QuoteRate,
	}
}

// upsert maps a positive priced result onto the v1 signal payload,
// opening a new episode or advancing the active one's revision.
func (e *Engine) upsert(d direction, res pricing.Result, nowMS int64) (Upsert, error) {
	ep, ok := e.episodes[d]
	if !ok {
		if nowMS > maxCounter {
			return Upsert{}, fmt.Errorf("engine: clock %d outside counter range", nowMS)
		}
		if e.episodeCounter >= maxCounter {
			return Upsert{}, fmt.Errorf("engine: episode counter exhausted")
		}
		id := fmt.Sprintf("%s-%d-%d", d.key(), nowMS, e.episodeCounter+1)
		if e.cfg.EpisodePrefix != "" {
			id = e.cfg.EpisodePrefix + "-" + id
		}
		ep = &episode{id: id, firstSeen: nowMS}
		e.episodeCounter++
		e.episodes[d] = ep
	}
	if ep.revision >= maxCounter {
		return Upsert{}, fmt.Errorf("engine: episode %s exhausted the revision range", ep.id)
	}
	ep.revision++
	ep.expiresAt = e.expiry(d)
	buySt, sellSt := e.books[d.buyVenue], e.books[d.sellVenue]
	return Upsert{
		Type:  "signal.upsert.v1",
		Epoch: e.cfg.Epoch,
		Signal: Signal{
			EpisodeID:          ep.id,
			Revision:           ep.revision,
			Status:             "active",
			Mode:               e.cfg.Mode,
			Strategy:           res.Strategy,
			ModelVersion:       e.cfg.ModelVersion,
			PresetVersion:      res.PresetVersion,
			CatalogVersion:     e.cfg.CatalogVersion,
			FirstSeenMS:        ep.firstSeen,
			LastSeenMS:         nowMS,
			CalculatedAtMS:     nowMS,
			ExpiresAtMS:        ep.expiresAt,
			MaxAgeMS:           e.cfg.MaxAgeMS,
			MaxLegDifferenceMS: e.cfg.MaxLegDifferenceMS,
			RequestedQuote:     res.RequestedQuote,
			Fill:               res.Fill,
			Buy:                signalLeg(res.Buy, buySt, buySt.Asks),
			Sell:               signalLeg(res.Sell, sellSt, sellSt.Bids),
			Prefunded: Prefunded{
				BuyQuote: Money{AssetID: res.Buy.QuoteAssetID, Amount: res.RequiredPrefundedBuyQuote},
				SellBase: Money{AssetID: res.Sell.BaseAssetID, Amount: res.RequiredPrefundedSellBase},
			},
			ExecutionBufferQuote:    res.ExecutionBufferQuote,
			RebalancingQuote:        res.RebalancingQuote,
			NetProfitQuote:          res.NetProfitQuote,
			ReturnDenominatorQuote:  res.ReturnDenominatorQuote,
			ReturnOnPurchaseCostPct: res.ReturnOnPurchaseCostPct,
			Assumptions:             res.Assumptions,
		},
	}, nil
}

// withdraw closes the direction's episode with the next revision.
func (e *Engine) withdraw(d direction, reason string, nowMS int64) Withdrawal {
	ep := e.episodes[d]
	delete(e.episodes, d)
	return Withdrawal{
		Type:          "signal.withdraw.v1",
		Epoch:         e.cfg.Epoch,
		EpisodeID:     ep.id,
		Revision:      ep.revision + 1,
		WithdrawnAtMS: nowMS,
		ExpiresAtMS:   ep.expiresAt,
		Reason:        reason,
	}
}

// expiry is the inclusive freshness boundary of the older book.
func (e *Engine) expiry(d direction) int64 {
	return minInt64(sourceTime(e.books[d.buyVenue]), sourceTime(e.books[d.sellVenue])) + e.cfg.MaxAgeMS
}

func sourceTime(st book.State) int64 {
	if st.SourceTimeMS == nil {
		return 0
	}
	return *st.SourceTimeMS
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
