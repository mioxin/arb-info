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
	// The whole book was consumed: it limits the route only when the
	// budget is not already fully spent.
	return qt, remaining.Sign() > 0, nil
}

// sideDepthRat returns the total exact quantity on one side.
func sideDepthRat(pl parsedLeg) *big.Rat {
	total := new(big.Rat)
	for _, lv := range pl.levels {
		total.Add(total, lv.qtyR)
	}
	return total
}

// executableQuantity returns the largest exact step multiple whose buy
// cost plus the ACTUAL buy fee (including the third-asset 8-decimal
// ceiling) fits the budget, capped by the sell depth. The continuous
// bound qAff is the search ceiling; the monotone cost-plus-fee condition
// is evaluated exactly at each candidate, so rounding never rejects an
// affordable lot nor accepts an unaffordable one.
func executableQuantity(pl parsedLeg, fee Fee, budget *apd.Decimal, stepStr string, sellDepth, qAff *big.Rat) (string, error) {
	cap := new(big.Rat).Set(qAff)
	if sellDepth.Cmp(cap) < 0 {
		cap.Set(sellDepth)
	}
	stepCoeff, stepExp, err := coeffExp(stepStr)
	if err != nil || stepCoeff.Sign() <= 0 {
		return "", fmt.Errorf("pricing: combined step %q is not a positive wire decimal", stepStr)
	}
	stepR := new(big.Rat).SetFrac(stepCoeff, pow10(stepExp))
	if cap.Sign() <= 0 {
		return "0", nil
	}
	scaled := new(big.Rat).Quo(cap, stepR)
	if scaled.Sign() <= 0 {
		return "0", nil
	}
	nHi := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	if nHi.Sign() <= 0 {
		return "0", nil
	}
	fits := func(n *big.Int) (bool, error) {
		qCoeff := new(big.Int).Mul(n, stepCoeff)
		qStr := formatCoeff(qCoeff, stepExp)
		q, err := parseWire(qStr, "candidate quantity")
		if err != nil {
			return false, err
		}
		_, gross, err := walk(pl, q)
		if err != nil {
			return false, err
		}
		_, feeQ, err := legFee(fee, q, gross)
		if err != nil {
			return false, err
		}
		total := gross
		if feeQ != nil {
			total, err = add(gross, feeQ)
			if err != nil {
				return false, err
			}
		}
		return cmp(total, budget) <= 0, nil
	}
	lo := big.NewInt(0)
	hi := new(big.Int).Set(nHi)
	// fits(0) holds vacuously; find the largest n with fits(n).
	for lo.Cmp(hi) < 0 {
		mid := new(big.Int).Add(lo, hi)
		mid.Add(mid, big.NewInt(1))
		mid.Div(mid, big.NewInt(2))
		ok, err := fits(mid)
		if err != nil {
			return "", err
		}
		if ok {
			lo.Set(mid)
		} else {
			hi.Sub(mid, big.NewInt(1))
		}
	}
	if lo.Sign() <= 0 {
		return "0", nil
	}
	qCoeff := new(big.Int).Mul(lo, stepCoeff)
	return formatCoeff(qCoeff, stepExp), nil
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
func legFee(f Fee, filled, gross *apd.Decimal) (FeeResult, *apd.Decimal, error) {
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
		if f.QuoteRate == "" {
			res.Amount = ""
			res.QuoteAmount = ""
			return res, nil, nil
		}
		qr, err := parsePositive(f.QuoteRate, "fee quote_rate")
		if err != nil {
			return res, nil, err
		}
		// The exchange charges fee units rounded up at 8 decimals. The
		// ceiling is computed in exact rationals: apd Quantize zeroes the
		// coefficient before rounding when the shift exceeds its digits,
		// so a sub-quantum positive fee would collapse to zero. The same
		// debit then feeds sizing, denominator and net.
		dueR, err := ratOfWire(f.RateFraction, "fee rate")
		if err != nil {
			return res, nil, err
		}
		grossR, err := ratOfWire(text(gross), "leg gross")
		if err != nil {
			return res, nil, err
		}
		dueR.Mul(dueR, grossR)
		qrR, err := ratOfWire(f.QuoteRate, "fee quote_rate")
		if err != nil {
			return res, nil, err
		}
		if dueR.Sign() == 0 {
			res.Amount = "0"
			res.QuoteRate = text(qr)
			res.QuoteAmount = "0"
			return res, apd.New(0, 0), nil
		}
		units := ratCeil8Rat(new(big.Rat).Quo(dueR, qrR))
		amountStr, err := ratEngineString(units)
		if err != nil {
			return res, nil, err
		}
		amount, err := parseWire(amountStr, "third-asset fee amount")
		if err != nil {
			return res, nil, err
		}
		quoteAmt, err := mul(amount, qr)
		if err != nil {
			return res, nil, err
		}
		res.Amount = text(amount)
		res.QuoteRate = text(qr)
		res.QuoteAmount = text(quoteAmt)
		return res, quoteAmt, nil
	}
	return res, nil, fmt.Errorf("pricing: unknown settlement %q", f.Settlement)
}

// feeKnown reports whether a fee's quote cost is computable at all.
func feeKnown(f Fee) bool {
	return f.RateFraction != "" &&
		!(f.Settlement == SettlementThird && f.QuoteRate == "")
}

// zeroFee reports the fee of a zero-quantity leg: exactly zero when the
// schedule is computable, unknown (empty) otherwise.
func zeroFee(f Fee) FeeResult {
	res := FeeResult{AssetID: f.AssetID, RateFraction: f.RateFraction}
	if !feeKnown(f) {
		return res
	}
	res.Amount = "0"
	res.QuoteAmount = "0"
	res.QuoteRate = "1"
	switch f.Settlement {
	case SettlementBase:
		if f.QuoteRate != "" {
			res.QuoteRate = f.QuoteRate
		}
	case SettlementThird:
		res.QuoteRate = f.QuoteRate
	}
	return res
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
		Fee:          zeroFee(fee),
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
	budget, err := parsePositive(req.RequestedQuote, "requested_quote")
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
		PresetVersion:        req.PresetVersion,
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
	// The buy fee is then charged at its ACTUAL post-rounding value: the
	// affordable step count is found by an exact monotone search over
	// the real cost-plus-fee condition, so a lot that fits with the
	// rounded fee is never rejected and one that does not fit is never
	// accepted.
	qAff, buyDepthOut, err := affordableQuantityRat(buy, r.BuyFee, budgetR)
	if err != nil {
		return Result{}, err
	}
	sellDepth := sideDepthRat(sell)
	sellDepthBound := sellDepth.Cmp(qAff) < 0

	qStr, err := executableQuantity(buy, r.BuyFee, budget, stepStr, sellDepth, qAff)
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
		res.Indicative = r.Strategy == StrategyTransfer
		if !feeKnown(r.BuyFee) || !feeKnown(r.SellFee) {
			res.NetProfitQuote = ""
			res.ReturnDenominatorQuote = ""
			res.ReturnOnPurchaseCostPct = ""
		}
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
		if (r.BuyFee.Settlement == SettlementBase || r.SellFee.Settlement == SettlementBase) && req.PrefundedSellBase == "" {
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

	// Pre-funded base coverage. Without a declared balance the sold
	// quantity would have to come from the buy leg net of its own base
	// fee, which cannot cover a same-quantity sale: any base-settled
	// fee requires a pre-placed balance. With one, the balance must
	// cover the full debit: the delivered quantity plus the sell-side
	// fee when that fee settles in base.
	baseFeeOnRoute := r.BuyFee.Settlement == SettlementBase || r.SellFee.Settlement == SettlementBase
	requiredPrefunded := new(apd.Decimal).Set(q)
	if r.SellFee.Settlement == SettlementBase && r.SellFee.RateFraction != "" {
		sellRate, err := parseWire(r.SellFee.RateFraction, "sell fee rate")
		if err != nil {
			return res, err
		}
		sellBaseFee, err := mul(sellRate, q)
		if err != nil {
			return res, err
		}
		requiredPrefunded, err = add(requiredPrefunded, sellBaseFee)
		if err != nil {
			return res, err
		}
	}
	res.RequiredPrefundedSellBase = text(requiredPrefunded)
	if req.PrefundedSellBase == "" {
		if baseFeeOnRoute {
			exclusions = append(exclusions, ExclPrefundedBaseRequired)
		}
	} else {
		bal, err := parsePositive(req.PrefundedSellBase, "prefunded_sell_base")
		if err != nil {
			return res, err
		}
		if cmp(requiredPrefunded, bal) > 0 {
			exclusions = append(exclusions, ExclInsufficientPrefundedBase)
		}
	}

	// Fees in their actual settlement currency.
	buyFeeRes, buyFeeQ, err := legFee(r.BuyFee, q, grossBuy)
	if err != nil {
		return res, err
	}
	res.Buy.Fee = buyFeeRes
	sellFeeRes, sellFeeQ, err := legFee(r.SellFee, q, grossSell)
	if err != nil {
		return res, err
	}
	res.Sell.Fee = sellFeeRes
	if r.BuyFee.Settlement == SettlementQuote && buyFeeQ != nil {
		buyDebit, err := add(grossBuy, buyFeeQ)
		if err != nil {
			return res, err
		}
		res.RequiredPrefundedBuyQuote = text(buyDebit)
	} else if r.BuyFee.Settlement == SettlementQuote {
		res.RequiredPrefundedBuyQuote = ""
	} else {
		res.RequiredPrefundedBuyQuote = text(grossBuy)
	}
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

	// Costs. A total is reported only when every cost that feeds it is
	// known; a missing fee never becomes a zero.
	netKnown := buyFeeQ != nil && sellFeeQ != nil
	denKnown := buyFeeQ != nil
	if r.Strategy == StrategyTransfer && !req.Transfer.FeeKnown {
		netKnown = false
	}
	net := apd.New(0, 0)
	denominator := apd.New(0, 0)
	if netKnown {
		var err error
		net, err = sub(grossSell, grossBuy)
		if err != nil {
			return res, err
		}
		net, err = sub(net, buyFeeQ)
		if err != nil {
			return res, err
		}
		net, err = sub(net, sellFeeQ)
		if err != nil {
			return res, err
		}
		net, err = sub(net, execBuffer)
		if err != nil {
			return res, err
		}
		net, err = sub(net, rebal)
		if err != nil {
			return res, err
		}
	}
	if denKnown {
		var err error
		denominator, err = add(grossBuy, buyFeeQ)
		if err != nil {
			return res, err
		}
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
			if netKnown {
				net, err = sub(net, fee)
				if err != nil {
					return res, err
				}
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

	if netKnown {
		res.NetProfitQuote = text(net)
	} else {
		res.NetProfitQuote = ""
	}
	if denKnown {
		res.ReturnDenominatorQuote = text(denominator)
	} else {
		res.ReturnDenominatorQuote = ""
	}
	if netKnown && denKnown {
		p, err := pct(net, denominator)
		if err != nil {
			return res, err
		}
		res.ReturnOnPurchaseCostPct = p
	} else {
		res.ReturnOnPurchaseCostPct = ""
	}
	res.Exclusions = exclusions
	res.Assumptions = assumptions
	finalize(&res)
	return res, nil
}

// finalize derives the ranking flags from the computed state.
func finalize(res *Result) {
	// Positive means a KNOWN net strictly greater than zero: a break-even
	// or unknown-cost route is never positive.
	res.Positive = res.NetProfitQuote != "" &&
		res.NetProfitQuote != "0" &&
		res.NetProfitQuote[0] != '-'
	res.Eligible = res.Strategy == StrategyPrefunded &&
		res.Scenario == ScenarioTakerTaker &&
		len(res.Exclusions) == 0
}
