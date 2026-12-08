package pricing

import (
	"fmt"
	"math/big"

	"github.com/cockroachdb/apd/v3"
)

// parsedLeg holds a leg's validated decimals and exact rational mirrors
// for the sizing bound.
type parsedLeg struct {
	tick, step, minQty, minNotional *apd.Decimal
	levels                          []parsedLevel
}

type parsedLevel struct {
	price, quantity *apd.Decimal
	priceR, qtyR    *big.Rat
}

func parseLegDecimals(l Leg) (parsedLeg, error) {
	pl := parsedLeg{}
	var err error
	if pl.tick, err = parsePositive(l.PriceTick, "price_tick"); err != nil {
		return pl, err
	}
	if pl.step, err = parsePositive(l.QuantityStep, "quantity_step"); err != nil {
		return pl, err
	}
	minQty := l.MinQuantity
	if minQty == "" {
		minQty = "0"
	}
	if pl.minQty, err = parseWire(minQty, "min_quantity"); err != nil {
		return pl, err
	}
	minNotional := l.MinNotional
	if minNotional == "" {
		minNotional = "0"
	}
	if pl.minNotional, err = parseWire(minNotional, "min_notional"); err != nil {
		return pl, err
	}
	for _, lv := range l.Levels {
		p, err := parsePositive(lv.Price, "level price")
		if err != nil {
			return pl, err
		}
		q, err := parsePositive(lv.Quantity, "level quantity")
		if err != nil {
			return pl, err
		}
		pR, err := ratOfWire(lv.Price, "level price")
		if err != nil {
			return pl, err
		}
		qR, err := ratOfWire(lv.Quantity, "level quantity")
		if err != nil {
			return pl, err
		}
		pl.levels = append(pl.levels, parsedLevel{price: p, quantity: q, priceR: pR, qtyR: qR})
	}
	return pl, nil
}

// feeUnitRat returns the fee's exact quote cost per one unit of base
// executed at the given level price, mirroring the settlement rules.
func feeUnitRat(f Fee, priceR *big.Rat) (*big.Rat, error) {
	if f.RateFraction == "" {
		return nil, nil
	}
	rate, err := ratOfWire(f.RateFraction, "fee rate")
	if err != nil {
		return nil, err
	}
	switch f.Settlement {
	case SettlementQuote, SettlementThird:
		return new(big.Rat).Mul(rate, priceR), nil
	case SettlementBase:
		if f.QuoteRate != "" {
			qr, err := ratOfWire(f.QuoteRate, "fee quote_rate")
			if err != nil {
				return nil, err
			}
			return new(big.Rat).Mul(rate, qr), nil
		}
		// Without an explicit rate the base fee's quote value is
		// rate x fill price by algebra.
		return new(big.Rat).Mul(rate, priceR), nil
	}
	return nil, fmt.Errorf("pricing: unknown settlement %q", f.Settlement)
}

// affordableQuantityRat walks the buy asks in exact rationals and returns
// the largest continuous quantity whose buy cost plus buy fee fits the
// budget, and whether the depth ran out before the budget did. The
// continuous bound is a rational: the per-level division is not a finite
// decimal in general, so the sizing domain never touches rounded values.
func affordableQuantityRat(pl parsedLeg, fee Fee, budgetR *big.Rat) (*big.Rat, bool, error) {
	remaining := new(big.Rat).Set(budgetR)
	qt := new(big.Rat)
	for _, lv := range pl.levels {
		unit, err := feeUnitRat(fee, lv.priceR)
		if err != nil {
			return nil, false, err
		}
		unitCost := new(big.Rat).Set(lv.priceR)
		if unit != nil {
			unitCost.Add(unitCost, unit)
		}
		fullCost := new(big.Rat).Mul(unitCost, lv.qtyR)
		if remaining.Cmp(fullCost) >= 0 {
			qt.Add(qt, lv.qtyR)
			remaining.Sub(remaining, fullCost)
			continue
		}
		// Partial level: the budget caps the quantity here.
		qLevel := new(big.Rat).Quo(remaining, unitCost)
		if qLevel.Cmp(lv.qtyR) > 0 {
			qLevel.Set(lv.qtyR)
		}
		qt.Add(qt, qLevel)
		return qt, false, nil
	}
	return qt, true, nil
}

// sideDepthRat returns the total exact quantity on one side.
func sideDepthRat(pl parsedLeg) *big.Rat {
	total := new(big.Rat)
	for _, lv := range pl.levels {
		total.Add(total, lv.qtyR)
	}
	return total
}

// walk fills exactly q against the parsed levels and returns the fills and
// the exact gross quote. q must not exceed the levels' total quantity.
func walk(pl parsedLeg, q *apd.Decimal) ([]Fill, *apd.Decimal, error) {
	fills := []Fill{}
	gross := apd.New(0, 0)
	remaining := q
	for _, lv := range pl.levels {
		if remaining.Sign() <= 0 {
			break
		}
		take := lv.quantity
		if cmp(remaining, lv.quantity) < 0 {
			take = remaining
		}
		takeGross, err := mul(lv.price, take)
		if err != nil {
			return nil, nil, err
		}
		fills = append(fills, Fill{
			Price:      text(lv.price),
			Quantity:   text(take),
			GrossQuote: text(takeGross),
		})
		gross, err = add(gross, takeGross)
		if err != nil {
			return nil, nil, err
		}
		remaining, err = sub(remaining, take)
		if err != nil {
			return nil, nil, err
		}
	}
	if remaining.Sign() > 0 {
		return nil, nil, fmt.Errorf("pricing: walk: quantity exceeds depth")
	}
	return fills, gross, nil
}

// sideDepth returns the total quantity on one side.
func sideDepth(pl parsedLeg) (*apd.Decimal, error) {
	total := apd.New(0, 0)
	for _, lv := range pl.levels {
		var err error
		total, err = add(total, lv.quantity)
		if err != nil {
			return nil, err
		}
	}
	return total, nil
}

// legFee computes the fee charged on one executed leg. The returned quote
// amount is "" when it is unknown (an exclusion the caller must record).
func legFee(f Fee, fills []Fill, filled, gross *apd.Decimal) (FeeResult, *apd.Decimal, error) {
	res := FeeResult{AssetID: f.AssetID, RateFraction: f.RateFraction}
	if f.RateFraction == "" {
		res.Amount = ""
		res.QuoteAmount = ""
		res.QuoteRate = ""
		return res, nil, nil
	}
	rate, err := parseWire(f.RateFraction, "fee rate")
	if err != nil {
		return res, nil, err
	}
	switch f.Settlement {
	case SettlementQuote:
		amt, err := mul(rate, gross)
		if err != nil {
			return res, nil, err
		}
		res.Amount = text(amt)
		res.QuoteRate = "1"
		res.QuoteAmount = text(amt)
		return res, amt, nil
	case SettlementBase:
		baseAmt, err := mul(rate, filled)
		if err != nil {
			return res, nil, err
		}
		res.Amount = text(baseAmt)
		if f.QuoteRate != "" {
			qr, err := parsePositive(f.QuoteRate, "fee quote_rate")
			if err != nil {
				return res, nil, err
			}
			quoteAmt, err := mul(baseAmt, qr)
			if err != nil {
				return res, nil, err
			}
			res.QuoteRate = text(qr)
			res.QuoteAmount = text(quoteAmt)
			return res, quoteAmt, nil
		}
		// Default: the base fee's quote value is rate x gross (the
		// volume-weighted price cancels), emitted for display only.
		quoteAmt, err := mul(rate, gross)
		if err != nil {
			return res, nil, err
		}
		v, err := vwap(gross, filled)
		if err != nil {
			return res, nil, err
		}
		res.QuoteRate = v
		res.QuoteAmount = text(quoteAmt)
		return res, quoteAmt, nil
	case SettlementThird:
		due, err := mul(rate, gross)
		if err != nil {
			return res, nil, err
		}
		if f.QuoteRate == "" {
			res.Amount = ""
			res.QuoteAmount = ""
			return res, nil, nil
		}
		qr, err := parsePositive(f.QuoteRate, "fee quote_rate")
		if err != nil {
			return res, nil, err
		}
		amt := new(apd.Decimal)
		if _, err := ceilCtx.Quo(amt, due, qr); err != nil {
			return res, nil, fmt.Errorf("pricing: third-asset fee: %w", err)
		}
		rounded, err := ceil8(amt)
		if err != nil {
			return res, nil, err
		}
		res.Amount = text(rounded)
		res.QuoteRate = text(qr)
		res.QuoteAmount = text(due)
		return res, due, nil
	}
	return res, nil, fmt.Errorf("pricing: unknown settlement %q", f.Settlement)
}

func zeroLeg(l Leg, fee Fee) LegResult {
	return LegResult{
		Venue:        l.Venue,
		Instrument:   l.Instrument,
		BaseAssetID:  l.BaseAssetID,
		QuoteAssetID: l.QuoteAssetID,
		BookEpoch:    l.BookEpoch,
		BookVersion:  l.BookVersion,
		SourceTimeMS: l.SourceTimeMS,
		ReceivedAtMS: l.ReceivedAtMS,
		PriceTick:    l.PriceTick,
		QuantityStep: l.QuantityStep,
		MinQuantity:  l.MinQuantity,
		MinNotional:  l.MinNotional,
		Fills:        []Fill{},
		FilledBase:   "0",
		GrossQuote:   "0",
		Fee: FeeResult{AssetID: fee.AssetID, RateFraction: fee.RateFraction,
			Amount: "", QuoteRate: "", QuoteAmount: ""},
	}
}

func legResult(l Leg, fills []Fill, filled, gross *apd.Decimal, fee FeeResult) LegResult {
	minQty := l.MinQuantity
	if minQty == "" {
		minQty = "0"
	}
	minNotional := l.MinNotional
	if minNotional == "" {
		minNotional = "0"
	}
	return LegResult{
		Venue:        l.Venue,
		Instrument:   l.Instrument,
		BaseAssetID:  l.BaseAssetID,
		QuoteAssetID: l.QuoteAssetID,
		BookEpoch:    l.BookEpoch,
		BookVersion:  l.BookVersion,
		SourceTimeMS: l.SourceTimeMS,
		ReceivedAtMS: l.ReceivedAtMS,
		PriceTick:    l.PriceTick,
		QuantityStep: l.QuantityStep,
		MinQuantity:  minQty,
		MinNotional:  minNotional,
		Fills:        fills,
		FilledBase:   text(filled),
		GrossQuote:   text(gross),
		Fee:          fee,
	}
}

func execute(req Request) (Result, error) {
	r := req.Route
	buy, err := parseLegDecimals(r.Buy)
	if err != nil {
		return Result{}, err
	}
	sell, err := parseLegDecimals(r.Sell)
	if err != nil {
		return Result{}, err
	}
	budgetR, err := ratOfWire(req.RequestedQuote, "requested_quote")
	if err != nil {
		return Result{}, err
	}
	execBuffer, err := parseWire(req.ExecutionBufferQuote, "execution_buffer_quote")
	if err != nil {
		return Result{}, err
	}
	rebal, err := parseWire(req.RebalancingQuote, "rebalancing_quote")
	if err != nil {
		return Result{}, err
	}

	res := Result{
		Strategy:             r.Strategy,
		Scenario:             r.Scenario,
		RequestedQuote:       req.RequestedQuote,
		ExecutionBufferQuote: req.ExecutionBufferQuote,
		RebalancingQuote:     req.RebalancingQuote,
	}
	exclusions := []string{}
	assumptions := []string{}
	if r.Strategy == StrategyPrefunded {
		assumptions = append(assumptions, AsmPreplacedSellBase)
	}

	// Combined quantity granularity of both markets.
	stepStr, err := lcmStep(r.Buy.QuantityStep, r.Sell.QuantityStep)
	if err != nil {
		return Result{}, err
	}

	// Sizing: the exact continuous quantity the budget affords on the
	// asks, capped by bid depth, then floored to the combined step. The
	// bound is rational; the executable quantity is a finite decimal.
	qAff, buyDepthOut, err := affordableQuantityRat(buy, r.BuyFee, budgetR)
	if err != nil {
		return Result{}, err
	}
	sellDepth := sideDepthRat(sell)
	qMax := new(big.Rat).Set(qAff)
	if qMax.Cmp(sellDepth) > 0 {
		qMax.Set(sellDepth)
	}
	sellDepthBound := sellDepth.Cmp(qAff) < 0

	qStr, err := stepFloor(qMax, stepStr)
	if err != nil {
		return Result{}, err
	}
	q, err := parseWire(qStr, "executable quantity")
	if err != nil {
		return Result{}, err
	}

	if q.Sign() <= 0 {
		res.Buy = zeroLeg(r.Buy, r.BuyFee)
		res.Sell = zeroLeg(r.Sell, r.SellFee)
		res.FilledBase = "0"
		res.Fill = "partial"
		res.TransferFeeQuote = "0"
		res.NetProfitQuote = "0"
		res.ReturnDenominatorQuote = "0"
		res.ReturnOnPurchaseCostPct = "0"
		exclusions = append(exclusions, ExclZeroQuantity)
		if buyDepthOut {
			exclusions = append(exclusions, ExclBuyDepth)
		}
		if sellDepthBound {
			exclusions = append(exclusions, ExclSellDepth)
		}
		if buy.minQty.Sign() > 0 || sell.minQty.Sign() > 0 {
			exclusions = append(exclusions, ExclMinQuantity)
		}
		if buy.minNotional.Sign() > 0 || sell.minNotional.Sign() > 0 {
			exclusions = append(exclusions, ExclMinNotional)
		}
		if r.BuyFee.Settlement == SettlementBase && req.PrefundedSellBase == "" {
			exclusions = append(exclusions, ExclPrefundedBaseRequired)
		}
		res.Exclusions = exclusions
		res.Assumptions = assumptions
		finalize(&res)
		return res, nil
	}

	// Execute the same quantity on both legs.
	buyFills, grossBuy, err := walk(buy, q)
	if err != nil {
		return Result{}, err
	}
	sellFills, grossSell, err := walk(sell, q)
	if err != nil {
		return res, err
	}
	res.FilledBase = text(q)
	res.Buy = legResult(r.Buy, buyFills, q, grossBuy, FeeResult{})
	res.Sell = legResult(r.Sell, sellFills, q, grossSell, FeeResult{})

	// Fill status: partial exactly when depth, not budget granularity,
	// capped the executable quantity.
	if buyDepthOut || sellDepthBound {
		res.Fill = "partial"
		if buyDepthOut {
			exclusions = append(exclusions, ExclBuyDepth)
		}
		if sellDepthBound {
			exclusions = append(exclusions, ExclSellDepth)
		}
	} else {
		res.Fill = "full"
	}

	// Venue limits after flooring.
	if cmp(q, buy.minQty) < 0 || cmp(q, sell.minQty) < 0 {
		exclusions = append(exclusions, ExclMinQuantity)
	}
	if cmp(grossBuy, buy.minNotional) < 0 || cmp(grossSell, sell.minNotional) < 0 {
		exclusions = append(exclusions, ExclMinNotional)
	}

	// Pre-funded base: the sold quantity must be covered by a pre-placed
	// balance; a base-settled buy fee without one blocks the route.
	if r.BuyFee.Settlement == SettlementBase {
		if req.PrefundedSellBase == "" {
			exclusions = append(exclusions, ExclPrefundedBaseRequired)
		} else {
			bal, err := parsePositive(req.PrefundedSellBase, "prefunded_sell_base")
			if err != nil {
				return res, err
			}
			if cmp(q, bal) > 0 {
				exclusions = append(exclusions, ExclInsufficientPrefundedBase)
			}
		}
	} else if req.PrefundedSellBase != "" {
		bal, err := parsePositive(req.PrefundedSellBase, "prefunded_sell_base")
		if err != nil {
			return res, err
		}
		if cmp(q, bal) > 0 {
			exclusions = append(exclusions, ExclInsufficientPrefundedBase)
		}
	}

	// Fees in their actual settlement currency.
	buyFeeRes, buyFeeQ, err := legFee(r.BuyFee, buyFills, q, grossBuy)
	if err != nil {
		return res, err
	}
	res.Buy.Fee = buyFeeRes
	sellFeeRes, sellFeeQ, err := legFee(r.SellFee, sellFills, q, grossSell)
	if err != nil {
		return res, err
	}
	res.Sell.Fee = sellFeeRes
	if r.BuyFee.RateFraction == "" {
		exclusions = append(exclusions, ExclUnknownFeeRate)
	}
	if r.SellFee.RateFraction == "" {
		exclusions = append(exclusions, ExclUnknownFeeRate)
	}
	if r.BuyFee.Settlement == SettlementThird && r.BuyFee.QuoteRate == "" {
		exclusions = append(exclusions, ExclUnknownFeeConversion)
	}
	if r.SellFee.Settlement == SettlementThird && r.SellFee.QuoteRate == "" {
		exclusions = append(exclusions, ExclUnknownFeeConversion)
	}
	if r.BuyFee.Settlement == SettlementBase && r.BuyFee.QuoteRate == "" {
		assumptions = append(assumptions, AsmBaseFeeVwap)
	}
	if r.SellFee.Settlement == SettlementBase && r.SellFee.QuoteRate == "" {
		assumptions = append(assumptions, AsmBaseFeeVwap)
	}

	// Costs.
	net, err := sub(grossSell, grossBuy)
	if err != nil {
		return res, err
	}
	denominator, err := add(grossBuy, apd.New(0, 0))
	if err != nil {
		return res, err
	}
	if buyFeeQ != nil {
		net, err = sub(net, buyFeeQ)
		if err != nil {
			return res, err
		}
		denominator, err = add(denominator, buyFeeQ)
		if err != nil {
			return res, err
		}
	}
	if sellFeeQ != nil {
		net, err = sub(net, sellFeeQ)
		if err != nil {
			return res, err
		}
	}
	net, err = sub(net, execBuffer)
	if err != nil {
		return res, err
	}
	net, err = sub(net, rebal)
	if err != nil {
		return res, err
	}

	// Transfer scenario costs and incompleteness.
	res.TransferFeeQuote = "0"
	if r.Strategy == StrategyTransfer {
		res.Indicative = true
		assumptions = append(assumptions, AsmTransferEstimate)
		t := req.Transfer
		if t.FeeKnown {
			fee, err := parseWire(t.FeeQuote, "transfer fee_quote")
			if err != nil {
				return res, err
			}
			res.TransferFeeQuote = text(fee)
			net, err = sub(net, fee)
			if err != nil {
				return res, err
			}
		} else {
			exclusions = append(exclusions, ExclIncompleteTransferFee)
		}
		if !t.LatencyKnown {
			exclusions = append(exclusions, ExclIncompleteTransferLatency)
		}
		if !t.AvailabilityKnown {
			exclusions = append(exclusions, ExclIncompleteTransferAvail)
		}
	}

	// Maker scenarios are hypothetical by construction.
	switch r.Scenario {
	case ScenarioMakerTaker, ScenarioTakerMaker, ScenarioMakerMaker:
		assumptions = append(assumptions, AsmMakerHypothetical)
	}

	res.NetProfitQuote = text(net)
	res.ReturnDenominatorQuote = text(denominator)
	p, err := pct(net, denominator)
	if err != nil {
		return res, err
	}
	res.ReturnOnPurchaseCostPct = p
	res.Exclusions = exclusions
	res.Assumptions = assumptions
	finalize(&res)
	return res, nil
}

// finalize derives the ranking flags from the computed state.
func finalize(res *Result) {
	res.Positive = res.NetProfitQuote != "" && res.NetProfitQuote[0] != '-'
	res.Eligible = res.Strategy == StrategyPrefunded &&
		res.Scenario == ScenarioTakerTaker &&
		len(res.Exclusions) == 0
}
