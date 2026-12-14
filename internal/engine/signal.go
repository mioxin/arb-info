package engine

import (
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/pricing"
)

// Signal is the v1 signal payload of an upsert mutation.
type Signal struct {
	EpisodeID               string    `json:"episode_id"`
	Revision                int64     `json:"revision"`
	Status                  string    `json:"status"`
	Mode                    string    `json:"mode"`
	Strategy                string    `json:"strategy"`
	ModelVersion            string    `json:"model_version"`
	PresetVersion           string    `json:"preset_version"`
	CatalogVersion          int64     `json:"catalog_version"`
	FirstSeenMS             int64     `json:"first_seen_ms"`
	LastSeenMS              int64     `json:"last_seen_ms"`
	CalculatedAtMS          int64     `json:"calculated_at_ms"`
	ExpiresAtMS             int64     `json:"expires_at_ms"`
	MaxAgeMS                int64     `json:"max_age_ms"`
	MaxLegDifferenceMS      int64     `json:"max_leg_difference_ms"`
	RequestedQuote          string    `json:"requested_quote"`
	Fill                    string    `json:"fill"`
	Buy                     Leg       `json:"buy"`
	Sell                    Leg       `json:"sell"`
	Prefunded               Prefunded `json:"prefunded"`
	ExecutionBufferQuote    string    `json:"execution_buffer_quote"`
	RebalancingQuote        string    `json:"rebalancing_quote"`
	NetProfitQuote          string    `json:"net_profit_quote"`
	ReturnDenominatorQuote  string    `json:"return_denominator_quote"`
	ReturnOnPurchaseCostPct string    `json:"return_on_purchase_cost_pct"`
	Assumptions             []string  `json:"assumptions"`
}

// Leg couples a priced leg result with the book quality and the source
// levels it consumed.
type Leg struct {
	Venue        string            `json:"venue"`
	Instrument   string            `json:"instrument"`
	BaseAssetID  string            `json:"base_asset_id"`
	QuoteAssetID string            `json:"quote_asset_id"`
	BookEpoch    string            `json:"book_epoch"`
	BookVersion  int64             `json:"book_version"`
	SourceTimeMS int64             `json:"source_time_ms"`
	ReceivedAtMS int64             `json:"received_at_ms"`
	Quality      string            `json:"quality"`
	PriceTick    string            `json:"price_tick"`
	QuantityStep string            `json:"quantity_step"`
	MinQuantity  string            `json:"min_quantity"`
	MinNotional  string            `json:"min_notional"`
	Levels       []book.Level      `json:"levels"`
	FilledBase   string            `json:"filled_base"`
	GrossQuote   string            `json:"gross_quote"`
	Fee          pricing.FeeResult `json:"fee"`
}

// Prefunded states the balances the operator must hold to take the
// opportunity: the full purchase spend including the buy fee, and the base
// amount to sell.
type Prefunded struct {
	BuyQuote Money `json:"buy_quote"`
	SellBase Money `json:"sell_base"`
}

// Money is one asset amount.
type Money struct {
	AssetID string `json:"asset_id"`
	Amount  string `json:"amount"`
}

// signalLeg merges a priced leg result with its book's quality and levels.
func signalLeg(res pricing.LegResult, st book.State, levels []book.Level) Leg {
	return Leg{
		Venue:        res.Venue,
		Instrument:   res.Instrument,
		BaseAssetID:  res.BaseAssetID,
		QuoteAssetID: res.QuoteAssetID,
		BookEpoch:    res.BookEpoch,
		BookVersion:  res.BookVersion,
		SourceTimeMS: res.SourceTimeMS,
		ReceivedAtMS: res.ReceivedAtMS,
		Quality:      st.Quality,
		PriceTick:    res.PriceTick,
		QuantityStep: res.QuantityStep,
		MinQuantity:  res.MinQuantity,
		MinNotional:  res.MinNotional,
		Levels:       levels,
		FilledBase:   res.FilledBase,
		GrossQuote:   res.GrossQuote,
		Fee:          res.Fee,
	}
}
