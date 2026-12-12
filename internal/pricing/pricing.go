// Package pricing computes one spot route from two ready order books with
// exact decimal arithmetic and no network I/O. It is the single money
// implementation: calculation, filtering, ranking and alerts all consume the
// Result it returns.
//
// The route walks the buy venue's asks ascending and the sell venue's bids
// descending at the same executable quantity. Sizing floors that quantity to
// the least common multiple of both markets' quantity steps and keeps the
// buy cost plus the buy fee inside the requested quote budget; depth that
// runs out first caps the quantity and marks the fill partial. Venue limits
// (minimum quantity, minimum notional) and explicitly estimated costs are
// applied after flooring. Fee settlement comes in three currencies: quote,
// base (charged from the received base, converted at the explicit quote rate
// or the leg's volume-weighted fill price) and a third asset (requires an
// explicit conversion rate; without it the quote cost is unknown, the result
// is marked incomplete and can never be announced net-positive). Unknown
// values stay unknown: they are never replaced by zeros.
//
// Maker scenarios are computed identically but marked hypothetical and kept
// out of rankings and alerts. Transfer scenarios carry their own indicative
// model: known fees are charged, unknown fees, latency or availability mark
// the route incomplete, and the sale price at transfer arrival is an
// explicit scenario estimate.
package pricing

import (
	"fmt"
	"math/big"
)

// Route strategies and execution scenarios.
const (
	StrategyPrefunded = "spot_spot_prefunded"
	StrategyTransfer  = "spot_spot_transfer"

	ScenarioTakerTaker = "taker_taker"
	ScenarioMakerTaker = "maker_taker"
	ScenarioTakerMaker = "taker_maker"
	ScenarioMakerMaker = "maker_maker"

	SettlementQuote = "quote"
	SettlementBase  = "base"
	SettlementThird = "third"
)

// Exclusion reasons. A result carrying any exclusion is never eligible for
// rankings or alerts; the money fields remain the honest computation.
const (
	ExclZeroQuantity              = "zero_quantity"
	ExclBuyDepth                  = "insufficient_buy_depth"
	ExclSellDepth                 = "insufficient_sell_depth"
	ExclMinQuantity               = "below_min_quantity"
	ExclMinNotional               = "below_min_notional"
	ExclUnknownFeeRate            = "unknown_fee_rate"
	ExclUnknownFeeConversion      = "unknown_fee_conversion"
	ExclPrefundedBaseRequired     = "prefunded_base_required"
	ExclInsufficientPrefundedBase = "insufficient_prefunded_base"
	ExclIncompleteTransferFee     = "incomplete_transfer_fee"
	ExclIncompleteTransferLatency = "incomplete_transfer_latency"
	ExclIncompleteTransferAvail   = "incomplete_transfer_availability"
)

// Assumption ids explaining the model behind the numbers.
const (
	AsmPreplacedSellBase = "preplaced_sell_base_assumed"
	AsmBaseFeeVwap       = "base_fee_quote_rate_vwap"
	AsmMakerHypothetical = "maker_fill_hypothetical"
	AsmTransferEstimate  = "transfer_scenario_estimate"
)

// maxCounter is the largest integer the v1 contracts allow on the wire.
const maxCounter = int64(9007199254740991)

// Level is one aggregated book level, in the exact wire decimal form.
type Level struct {
	Price    string `json:"price"`
	Quantity string `json:"quantity"`
}

// Leg is one side of a route: the book state and the market rules that a
// fill must respect.
type Leg struct {
	Venue        string  `json:"venue"`
	Instrument   string  `json:"instrument"`
	BaseAssetID  string  `json:"base_asset_id"`
	QuoteAssetID string  `json:"quote_asset_id"`
	BookEpoch    string  `json:"book_epoch"`
	BookVersion  int64   `json:"book_version"`
	SourceTimeMS int64   `json:"source_time_ms"`
	ReceivedAtMS int64   `json:"received_at_ms"`
	PriceTick    string  `json:"price_tick"`
	QuantityStep string  `json:"quantity_step"`
	MinQuantity  string  `json:"min_quantity"`
	MinNotional  string  `json:"min_notional"`
	Levels       []Level `json:"levels"`
}

// Fee is one leg's fee schedule from the preset. RateFraction is "" when the
// applicable rate is unknown. QuoteRate, when set, is the explicit quote
// value of one unit of the fee asset (units of quote per fee asset unit).
type Fee struct {
	RateFraction string `json:"rate_fraction"`
	AssetID      string `json:"asset_id"`
	Settlement   string `json:"settlement"`
	QuoteRate    string `json:"quote_rate,omitempty"`
}

// Transfer describes the indicative rebalancing leg of a transfer route.
// Unknown values are represented by their Known flags, never by zeros.
type Transfer struct {
	Network           string `json:"network"`
	FeeKnown          bool   `json:"fee_known"`
	FeeQuote          string `json:"fee_quote,omitempty"`
	LatencyKnown      bool   `json:"latency_known"`
	LatencyMS         int64  `json:"latency_ms,omitempty"`
	AvailabilityKnown bool   `json:"availability_known"`
	Availability      string `json:"availability,omitempty"`
	Source            string `json:"source,omitempty"`
	CheckedAtMS       int64  `json:"checked_at_ms,omitempty"`
}

// Route couples the two legs with their fee schedules.
type Route struct {
	Strategy string `json:"strategy"`
	Scenario string `json:"scenario"`
	Buy      Leg    `json:"buy"`
	Sell     Leg    `json:"sell"`
	BuyFee   Fee    `json:"buy_fee"`
	SellFee  Fee    `json:"sell_fee"`
}

// Request is one priced route evaluation. PresetVersion binds the fee
// schedules to the recorded preset revision, date and source.
type Request struct {
	Route                Route     `json:"route"`
	PresetVersion        string    `json:"preset_version"`
	RequestedQuote       string    `json:"requested_quote"`
	ExecutionBufferQuote string    `json:"execution_buffer_quote"`
	RebalancingQuote     string    `json:"rebalancing_quote"`
	Transfer             *Transfer `json:"transfer,omitempty"`
	PrefundedSellBase    string    `json:"prefunded_sell_base,omitempty"`
}

// Fill is one consumed book level.
type Fill struct {
	Price      string `json:"price"`
	Quantity   string `json:"quantity"`
	GrossQuote string `json:"gross_quote"`
}

// FeeResult reports the charged fee. Unknown amounts are empty strings.
type FeeResult struct {
	AssetID      string `json:"asset_id"`
	RateFraction string `json:"rate_fraction"`
	Amount       string `json:"amount"`
	QuoteRate    string `json:"quote_rate"`
	QuoteAmount  string `json:"quote_amount"`
}

// LegResult echoes the leg identity and reports its execution.
type LegResult struct {
	Venue        string    `json:"venue"`
	Instrument   string    `json:"instrument"`
	BaseAssetID  string    `json:"base_asset_id"`
	QuoteAssetID string    `json:"quote_asset_id"`
	BookEpoch    string    `json:"book_epoch"`
	BookVersion  int64     `json:"book_version"`
	SourceTimeMS int64     `json:"source_time_ms"`
	ReceivedAtMS int64     `json:"received_at_ms"`
	PriceTick    string    `json:"price_tick"`
	QuantityStep string    `json:"quantity_step"`
	MinQuantity  string    `json:"min_quantity"`
	MinNotional  string    `json:"min_notional"`
	Fills        []Fill    `json:"fills"`
	FilledBase   string    `json:"filled_base"`
	GrossQuote   string    `json:"gross_quote"`
	Fee          FeeResult `json:"fee"`
}

// Result is the complete, deterministic outcome of one route. Positive
// reports a positive net profit under the stated assumptions; Eligible
// reports whether the route may enter rankings and alerts at all.
type Result struct {
	Strategy                  string    `json:"strategy"`
	PresetVersion             string    `json:"preset_version"`
	Scenario                  string    `json:"scenario"`
	RequestedQuote            string    `json:"requested_quote"`
	FilledBase                string    `json:"filled_base"`
	RequiredPrefundedSellBase string    `json:"-"`
	RequiredPrefundedBuyQuote string    `json:"-"`
	Fill                      string    `json:"fill"`
	Buy                       LegResult `json:"buy"`
	Sell                      LegResult `json:"sell"`
	ExecutionBufferQuote      string    `json:"execution_buffer_quote"`
	RebalancingQuote          string    `json:"rebalancing_quote"`
	TransferFeeQuote          string    `json:"transfer_fee_quote"`
	NetProfitQuote            string    `json:"net_profit_quote"`
	ReturnDenominatorQuote    string    `json:"return_denominator_quote"`
	ReturnOnPurchaseCostPct   string    `json:"return_on_purchase_cost_pct"`
	Positive                  bool      `json:"positive"`
	Eligible                  bool      `json:"eligible"`
	Indicative                bool      `json:"indicative"`
	Assumptions               []string  `json:"assumptions"`
	Exclusions                []string  `json:"exclusions"`
}

// Execute prices one request. Malformed input (non-decimal fields, unsorted
// books, mismatched asset identities, unknown vocabulary) is a returned
// error; honest but blocking market states (unknown fees, exhausted depth,
// violated limits, incomplete transfers) are Exclusions on a computed
// Result.
func Execute(req Request) (Result, error) {
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	return execute(req)
}

func validateRequest(req Request) error {
	r := req.Route
	switch r.Strategy {
	case StrategyPrefunded, StrategyTransfer:
	default:
		return fmt.Errorf("pricing: unknown strategy %q", r.Strategy)
	}
	switch r.Scenario {
	case ScenarioTakerTaker, ScenarioMakerTaker, ScenarioTakerMaker, ScenarioMakerMaker:
	default:
		return fmt.Errorf("pricing: unknown scenario %q", r.Scenario)
	}
	if _, err := parsePositive(req.RequestedQuote, "requested_quote"); err != nil {
		return err
	}
	if req.PresetVersion == "" {
		return fmt.Errorf("pricing: preset_version is required")
	}
	for name, amount := range map[string]string{
		"execution_buffer_quote": req.ExecutionBufferQuote,
		"rebalancing_quote":      req.RebalancingQuote,
	} {
		if _, err := parseWire(amount, name); err != nil {
			return err
		}
	}
	if req.PrefundedSellBase != "" {
		if _, err := parsePositive(req.PrefundedSellBase, "prefunded_sell_base"); err != nil {
			return err
		}
	}
	if err := validateLeg(r.Buy, "buy", true); err != nil {
		return err
	}
	if err := validateLeg(r.Sell, "sell", false); err != nil {
		return err
	}
	if r.Buy.BaseAssetID != r.Sell.BaseAssetID || r.Buy.QuoteAssetID != r.Sell.QuoteAssetID {
		return fmt.Errorf("pricing: route legs trade different assets")
	}
	if err := validateFee(r.BuyFee, "buy", r.Buy); err != nil {
		return err
	}
	if err := validateFee(r.SellFee, "sell", r.Sell); err != nil {
		return err
	}
	if req.Transfer != nil && req.Route.Strategy != StrategyTransfer {
		return fmt.Errorf("pricing: transfer data on a %s route", r.Strategy)
	}
	if req.Route.Strategy == StrategyTransfer && req.Transfer == nil {
		return fmt.Errorf("pricing: transfer route without transfer data")
	}
	if t := req.Transfer; t != nil {
		if t.Network == "" {
			return fmt.Errorf("pricing: transfer network is required")
		}
		if t.Source == "" {
			return fmt.Errorf("pricing: transfer source is required")
		}
		if t.CheckedAtMS < 1 || t.CheckedAtMS > maxCounter {
			return fmt.Errorf("pricing: transfer checked_at_ms must be a known timestamp within the contract counter range")
		}
		if t.FeeKnown {
			if _, err := parseWire(t.FeeQuote, "transfer fee_quote"); err != nil {
				return err
			}
		} else if t.FeeQuote != "" {
			return fmt.Errorf("pricing: transfer fee_quote set but fee_known is false")
		}
		if t.LatencyKnown {
			if t.LatencyMS < 1 {
				return fmt.Errorf("pricing: transfer latency_ms must be positive when known")
			}
		} else if t.LatencyMS != 0 {
			return fmt.Errorf("pricing: transfer latency_ms set but latency_known is false")
		}
		if t.AvailabilityKnown {
			if t.Availability == "" {
				return fmt.Errorf("pricing: transfer availability is required when known")
			}
		} else if t.Availability != "" {
			return fmt.Errorf("pricing: transfer availability set but availability_known is false")
		}
	}
	return nil
}

func validateLeg(l Leg, name string, ascending bool) error {
	for what, s := range map[string]string{
		"venue":          l.Venue,
		"instrument":     l.Instrument,
		"base_asset_id":  l.BaseAssetID,
		"quote_asset_id": l.QuoteAssetID,
		"book_epoch":     l.BookEpoch,
	} {
		if s == "" {
			return fmt.Errorf("pricing: %s leg: %s is required", name, what)
		}
	}
	if l.BookVersion < 1 || l.BookVersion > maxCounter {
		return fmt.Errorf("pricing: %s leg: book_version must be within the contract counter range", name)
	}
	if l.SourceTimeMS < 0 || l.SourceTimeMS > maxCounter ||
		l.ReceivedAtMS < 0 || l.ReceivedAtMS > maxCounter {
		return fmt.Errorf("pricing: %s leg: book times must be within the contract counter range", name)
	}
	if _, err := parsePositive(l.QuantityStep, name+" quantity_step"); err != nil {
		return err
	}
	if l.MinQuantity == "" {
		l.MinQuantity = "0"
	}
	if _, err := parseWire(l.MinQuantity, name+" min_quantity"); err != nil {
		return err
	}
	if l.MinNotional == "" {
		l.MinNotional = "0"
	}
	if _, err := parseWire(l.MinNotional, name+" min_notional"); err != nil {
		return err
	}
	if len(l.Levels) == 0 {
		return fmt.Errorf("pricing: %s leg: at least one level is required", name)
	}
	// Validation parses each field exactly once, in rationals: the grid
	// and ordering checks need no decimal objects.
	tickR, err := ratOfWire(l.PriceTick, name+" price_tick")
	if err != nil {
		return err
	}
	if tickR.Sign() <= 0 {
		return fmt.Errorf("pricing: %s price_tick must be positive", name)
	}
	prevR := new(big.Rat)
	havePrev := false
	for i, lv := range l.Levels {
		if err := validateLevel(lv, name, i); err != nil {
			return err
		}
		priceR, err := ratOfWire(lv.Price, name+" level price")
		if err != nil {
			return err
		}
		// A venue only quotes prices on its tick grid; an off-tick
		// level cannot be a real executable price.
		if !new(big.Rat).Quo(priceR, tickR).IsInt() {
			return fmt.Errorf("pricing: %s level %d price %s is not a multiple of tick %s", name, i, lv.Price, l.PriceTick)
		}
		if havePrev {
			rel := priceR.Cmp(prevR)
			if ascending && rel <= 0 {
				return fmt.Errorf("pricing: %s asks must strictly ascend at level %d", name, i)
			}
			if !ascending && rel >= 0 {
				return fmt.Errorf("pricing: %s bids must strictly descend at level %d", name, i)
			}
		}
		prevR.Set(priceR)
		havePrev = true
	}
	return nil
}

func validateLevel(lv Level, name string, i int) error {
	if _, err := parsePositive(lv.Price, fmt.Sprintf("%s level %d price", name, i)); err != nil {
		return err
	}
	if _, err := parsePositive(lv.Quantity, fmt.Sprintf("%s level %d quantity", name, i)); err != nil {
		return err
	}
	return nil
}

// validateFee checks one fee schedule against its leg's asset identities:
// quote settlement charges the quote asset, base settlement the base asset,
// and a third-asset fee must be neither.
func validateFee(f Fee, name string, leg Leg) error {
	switch f.Settlement {
	case SettlementQuote, SettlementBase, SettlementThird:
	default:
		return fmt.Errorf("pricing: %s fee: unknown settlement %q", name, f.Settlement)
	}
	if f.RateFraction != "" {
		if _, err := parseWire(f.RateFraction, name+" fee rate_fraction"); err != nil {
			return err
		}
	}
	if f.AssetID == "" {
		return fmt.Errorf("pricing: %s fee: asset_id is required", name)
	}
	switch f.Settlement {
	case SettlementQuote:
		if f.AssetID != leg.QuoteAssetID {
			return fmt.Errorf("pricing: %s fee: quote settlement must charge the quote asset %s", name, leg.QuoteAssetID)
		}
		if f.QuoteRate != "" {
			return fmt.Errorf("pricing: %s fee: quote settlement must not set quote_rate", name)
		}
	case SettlementBase:
		if f.AssetID != leg.BaseAssetID {
			return fmt.Errorf("pricing: %s fee: base settlement must charge the base asset %s", name, leg.BaseAssetID)
		}
	case SettlementThird:
		if f.AssetID == leg.QuoteAssetID || f.AssetID == leg.BaseAssetID {
			return fmt.Errorf("pricing: %s fee: third settlement must charge a third asset", name)
		}
	}
	if f.QuoteRate != "" {
		if _, err := parsePositive(f.QuoteRate, name+" fee quote_rate"); err != nil {
			return err
		}
	}
	return nil
}
