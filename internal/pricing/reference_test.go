package pricing

// Independent big.Rat reference. This file shares no code with the apd
// engine: it recomputes the money values of an executed route from exact
// rationals so randomized cross-checks and fixture expectations do not
// depend on the implementation under test.

import (
	"fmt"
	"math/big"
	"strings"
)

func ratFromWire(s string) (*big.Rat, error) {
	if !wireForm(s) {
		return nil, fmt.Errorf("reference: %q is not a wire decimal", s)
	}
	intPart, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i+1:]
	}
	r := new(big.Rat)
	if _, ok := r.SetString(intPart + "." + frac); !ok {
		return nil, fmt.Errorf("reference: %q unparseable", s)
	}
	return r, nil
}

func ratAdd(a, b *big.Rat) *big.Rat { return new(big.Rat).Add(a, b) }
func ratSub(a, b *big.Rat) *big.Rat { return new(big.Rat).Sub(a, b) }
func ratMul(a, b *big.Rat) *big.Rat { return new(big.Rat).Mul(a, b) }

// refWalk returns the gross quote of filling q against levels.
func refWalk(levels []Level, q *big.Rat) (*big.Rat, error) {
	gross := new(big.Rat)
	remaining := new(big.Rat).Set(q)
	for _, lv := range levels {
		if remaining.Sign() <= 0 {
			break
		}
		p, err := ratFromWire(lv.Price)
		if err != nil {
			return nil, err
		}
		qty, err := ratFromWire(lv.Quantity)
		if err != nil {
			return nil, err
		}
		take := new(big.Rat).Set(qty)
		if remaining.Cmp(qty) < 0 {
			take = new(big.Rat).Set(remaining)
		}
		gross = ratAdd(gross, ratMul(p, take))
		remaining = ratSub(remaining, take)
	}
	if remaining.Sign() > 0 {
		return nil, fmt.Errorf("reference: quantity exceeds depth")
	}
	return gross, nil
}

// refFeeQuote returns the fee's quote cost for a leg executed at quantity q
// with the given gross, mirroring the documented settlement rules.
func refFeeQuote(f Fee, filled, gross *big.Rat) (*big.Rat, error) {
	if f.RateFraction == "" {
		return nil, nil
	}
	rate, err := ratFromWire(f.RateFraction)
	if err != nil {
		return nil, err
	}
	switch f.Settlement {
	case SettlementQuote:
		return ratMul(rate, gross), nil
	case SettlementThird:
		// Without a conversion rate the quote cost is genuinely unknown:
		// mirror the engine's rule of leaving it out and marking the
		// route incomplete.
		if f.QuoteRate == "" {
			return nil, nil
		}
		qr, err := ratFromWire(f.QuoteRate)
		if err != nil {
			return nil, err
		}
		// The exchange charges fee units rounded UP at 8 decimals; the
		// quote debit is that amount at the conversion rate.
		due := ratMul(rate, gross)
		units := ratCeil8(new(big.Rat).Quo(due, qr))
		return ratMul(units, qr), nil
	case SettlementBase:
		if f.QuoteRate != "" {
			qr, err := ratFromWire(f.QuoteRate)
			if err != nil {
				return nil, err
			}
			return ratMul(rate, ratMul(filled, qr)), nil
		}
		return ratMul(rate, gross), nil
	}
	return nil, fmt.Errorf("reference: settlement %q", f.Settlement)
}

// refExecute recomputes the money fields of a route executed at a fixed
// quantity. It returns: grossBuy, grossSell, net, denominator, pct.
func refExecute(r Route, qStr, execBufferStr, rebalStr string) (grossBuy, grossSell, net, denominator, pctOut string, err error) {
	q, err := ratFromWire(qStr)
	if err != nil {
		return "", "", "", "", "", err
	}
	gb, err := refWalk(r.Buy.Levels, q)
	if err != nil {
		return "", "", "", "", "", err
	}
	gs, err := refWalk(r.Sell.Levels, q)
	if err != nil {
		return "", "", "", "", "", err
	}
	bf, err := refFeeQuote(r.BuyFee, q, gb)
	if err != nil {
		return "", "", "", "", "", err
	}
	sf, err := refFeeQuote(r.SellFee, q, gs)
	if err != nil {
		return "", "", "", "", "", err
	}
	execBuffer, err := ratFromWire(execBufferStr)
	if err != nil {
		return "", "", "", "", "", err
	}
	rebal, err := ratFromWire(rebalStr)
	if err != nil {
		return "", "", "", "", "", err
	}
	// A total is reported only when every cost feeding it is known;
	// unknown totals are empty strings, never zeros.
	if bf == nil || sf == nil {
		netOut := ""
		denOut := ""
		pctOut := ""
		if bf != nil {
			denOut = ratString(ratAdd(gb, bf))
		}
		return ratString(gb), ratString(gs), netOut, denOut, pctOut, nil
	}
	netR := ratSub(ratSub(ratSub(ratSub(gs, gb), bf), sf), ratAdd(execBuffer, rebal))
	den := ratAdd(gb, bf)
	pctR := new(big.Rat).Mul(netR, new(big.Rat).SetInt64(100))
	if den.Sign() > 0 {
		pctR = new(big.Rat).Quo(pctR, den)
	} else {
		pctR = new(big.Rat)
	}
	return ratString(gb), ratString(gs), ratString(netR), ratString(den), ratHalfEven8(pctR), nil
}

func bfOrZero(r *big.Rat) *big.Rat {
	if r == nil {
		return new(big.Rat)
	}
	return r
}

func sfOrZero(r *big.Rat) *big.Rat { return bfOrZero(r) }

// ratString renders an exact rational as a canonical decimal string.
func ratString(r *big.Rat) string {
	if r.Sign() == 0 {
		return "0"
	}
	neg := r.Sign() < 0
	abs := new(big.Rat).Abs(r)
	// Scale to an integer with as many fraction digits as needed.
	scale := 0
	scaled := new(big.Rat).Set(abs)
	for scaled.Denom().Cmp(big.NewInt(1)) != 0 && scale < 40 {
		scaled = ratMul(scaled, new(big.Rat).SetInt64(10))
		scale++
	}
	if scaled.Denom().Cmp(big.NewInt(1)) != 0 {
		return fmt.Sprintf("reference: %s needs more than 40 fraction digits", r.RatString())
	}
	digits := scaled.Num().String()
	intPart := digits
	frac := ""
	if scale > 0 {
		if len(digits) <= scale {
			digits = strings.Repeat("0", scale-len(digits)+1) + digits
		}
		cut := len(digits) - scale
		intPart, frac = digits[:cut], digits[cut:]
	}
	out := intPart
	if frac != "" {
		out += "." + frac
	}
	if neg {
		out = "-" + out
	}
	return canonicalString(out)
}

// ratCeil8 returns the smallest 8-decimal value not below r.
func ratCeil8(r *big.Rat) *big.Rat {
	scaled := ratMul(r, new(big.Rat).SetInt64(100000000))
	quo, rem := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if rem.Sign() > 0 && scaled.Sign() > 0 {
		quo = new(big.Int).Add(quo, big.NewInt(1))
	}
	return new(big.Rat).SetFrac(quo, big.NewInt(100000000))
}

// stepMultipleRat reports whether a wire decimal quantity is an exact
// integer multiple of a wire decimal step, by exact rational remainder.
func stepMultipleRat(qStr, stepStr string) (bool, error) {
	q, err := ratFromWire(qStr)
	if err != nil {
		return false, err
	}
	step, err := ratFromWire(stepStr)
	if err != nil {
		return false, err
	}
	if step.Sign() <= 0 {
		return false, fmt.Errorf("reference: step %s not positive", stepStr)
	}
	return new(big.Rat).Quo(q, step).IsInt(), nil
}

// ratHalfEven8 rounds an exact rational half-even at 8 fractional digits.
func ratHalfEven8(r *big.Rat) string {
	neg := r.Sign() < 0
	abs := new(big.Rat).Abs(r)
	scaled := ratMul(abs, new(big.Rat).SetInt64(100000000))
	quo, rem := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	// Compare twice the remainder with the denominator: an exact tie,
	// correct even for odd denominators.
	twice := new(big.Int).Mul(rem, big.NewInt(2))
	cmpHalf := twice.Cmp(scaled.Denom())
	roundUp := false
	if cmpHalf > 0 {
		roundUp = true
	} else if cmpHalf == 0 {
		// Half-even: round up when the last kept digit is odd.
		if quo.Bit(0) == 1 {
			roundUp = true
		}
	}
	if roundUp {
		quo = new(big.Int).Add(quo, big.NewInt(1))
	}
	out := ratString(new(big.Rat).SetFrac(quo, big.NewInt(100000000)))
	if neg && out != "0" {
		return "-" + out
	}
	return out
}
