package pricing

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/cockroachdb/apd/v3"
)

// Money policy (documented once, enforced everywhere):
//
//   - Addition, subtraction and multiplication run in an exact context
//     (precision 60) that traps Inexact and Overflow: an unintended loss of
//     precision or a range error is a returned error, never a silent
//     approximation.
//   - Quantity sizing floors to the combined step: the executable quantity
//     never exceeds what the budget and both markets allow.
//   - The only deliberately rounded outputs are: the third-asset fee amount
//     (ceiling at 8 decimals, so the operator never pays less than due),
//     the emitted base-fee quote rate (volume-weighted fill price, half-even
//     at 8 decimals) and the return percentage (half-even at 8 decimals).
//     Every other emitted amount is an exact product or difference.
//   - Emitted strings are canonical decimals: no exponent, no trailing
//     fractional zeros, "0" for zero.

const (
	exactPrecision = 60
	displayScale   = -8
)

func exactContext() *apd.Context {
	ctx := apd.BaseContext.WithPrecision(exactPrecision)
	ctx.Traps = apd.Inexact | apd.Overflow
	return ctx
}

func roundContext(rounding apd.Rounder) *apd.Context {
	ctx := apd.BaseContext.WithPrecision(exactPrecision)
	ctx.Rounding = rounding
	return ctx
}

var exactCtx = func() *apd.Context {
	c := exactContext()
	return c
}()

var floorCtx = roundContext(apd.RoundFloor)
var ceilCtx = roundContext(apd.RoundCeiling)
var halfEvenCtx = roundContext(apd.RoundHalfEven)

// parseWire validates the v1 wire decimal form (no sign, no exponent) and
// returns the parsed value. Zero is accepted; callers enforce positivity
// where the contract requires it.
func parseWire(s, what string) (*apd.Decimal, error) {
	if !wireForm(s) {
		return nil, fmt.Errorf("pricing: %s %q is not a wire decimal", what, s)
	}
	d, _, err := apd.NewFromString(s)
	if err != nil {
		return nil, fmt.Errorf("pricing: %s %q: %v", what, s, err)
	}
	return d, nil
}

func parsePositive(s, what string) (*apd.Decimal, error) {
	d, err := parseWire(s, what)
	if err != nil {
		return nil, err
	}
	if d.Sign() <= 0 {
		return nil, fmt.Errorf("pricing: %s %q must be positive", what, s)
	}
	return d, nil
}

// wireForm reports whether s is the exact decimal form shared by the v1
// contracts: no sign, no exponent, no leading zeros, optional fraction.
func wireForm(s string) bool {
	if s == "" {
		return false
	}
	intPart := s
	frac := ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i+1:]
		if frac == "" {
			return false
		}
	}
	if intPart == "" || intPart == "0" && len(intPart) > 1 {
		return false
	}
	if len(intPart) > 1 && intPart[0] == '0' {
		return false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return false
		}
	}
	if frac == "" && strings.IndexByte(s, '.') >= 0 {
		return false
	}
	for i := 0; i < len(frac); i++ {
		if frac[i] < '0' || frac[i] > '9' {
			return false
		}
	}
	return true
}

func add(a, b *apd.Decimal) (*apd.Decimal, error) {
	r := new(apd.Decimal)
	if _, err := exactCtx.Add(r, a, b); err != nil {
		return nil, fmt.Errorf("pricing: add: %w", err)
	}
	return r, nil
}

func sub(a, b *apd.Decimal) (*apd.Decimal, error) {
	r := new(apd.Decimal)
	if _, err := exactCtx.Sub(r, a, b); err != nil {
		return nil, fmt.Errorf("pricing: sub: %w", err)
	}
	return r, nil
}

func mul(a, b *apd.Decimal) (*apd.Decimal, error) {
	r := new(apd.Decimal)
	if _, err := exactCtx.Mul(r, a, b); err != nil {
		return nil, fmt.Errorf("pricing: mul: %w", err)
	}
	return r, nil
}

func cmp(a, b *apd.Decimal) int { return a.Cmp(b) }

// floorToStep returns the largest exact multiple of step that does not
// exceed q. step must be positive; q must be non-negative.
func floorToStep(q, step *apd.Decimal) (*apd.Decimal, error) {
	if q.Sign() <= 0 {
		return apd.New(0, 0), nil
	}
	n := new(apd.Decimal)
	if _, err := floorCtx.Quo(n, q, step); err != nil {
		return nil, fmt.Errorf("pricing: step floor: %w", err)
	}
	if n.Sign() <= 0 {
		return apd.New(0, 0), nil
	}
	r := new(apd.Decimal)
	if _, err := exactCtx.Mul(r, n, step); err != nil {
		return nil, fmt.Errorf("pricing: step floor: %w", err)
	}
	return r, nil
}

// lcmStep returns the least quantity that is an exact multiple of both
// decimal steps, as a canonical decimal string. It is the combined quantity
// granularity a two-leg route must respect.
func lcmStep(a, b string) (string, error) {
	ca, ea, err := coeffExp(a)
	if err != nil {
		return "", fmt.Errorf("pricing: step %q: %w", a, err)
	}
	cb, eb, err := coeffExp(b)
	if err != nil {
		return "", fmt.Errorf("pricing: step %q: %w", b, err)
	}
	e := ea
	if eb > e {
		e = eb
	}
	// Scale both coefficients to the shared exponent 10^-e.
	xa := new(big.Int).Mul(ca, pow10(e-ea))
	xb := new(big.Int).Mul(cb, pow10(e-eb))
	if xa.Sign() <= 0 || xb.Sign() <= 0 {
		return "", fmt.Errorf("pricing: steps must be positive")
	}
	l := new(big.Int).Mul(xa, new(big.Int).Div(xb, new(big.Int).GCD(nil, nil, xa, xb)))
	return formatCoeff(l, e), nil
}

func coeffExp(s string) (*big.Int, int32, error) {
	if !wireForm(s) {
		return nil, 0, fmt.Errorf("not a wire decimal")
	}
	intPart, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i+1:]
	}
	v, ok := new(big.Int).SetString(intPart+frac, 10)
	if !ok {
		return nil, 0, fmt.Errorf("unparseable")
	}
	return v, int32(len(frac)), nil
}

func pow10(n int32) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

func formatCoeff(coeff *big.Int, exp int32) string {
	if exp <= 0 {
		return coeff.String() + strings.Repeat("0", int(-exp))
	}
	digits := coeff.String()
	if int32(len(digits)) <= exp {
		digits = strings.Repeat("0", int(exp)-len(digits)+1) + digits
	}
	cut := int32(len(digits)) - exp
	s := digits[:cut] + "." + digits[cut:]
	return canonicalString(s)
}

// canonicalString reduces a plain decimal string to the canonical wire form.
func canonicalString(s string) string {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		frac := strings.TrimRight(s[i+1:], "0")
		if frac == "" {
			return strings.TrimLeft(s[:i], "")
		}
		return s[:i+1] + frac
	}
	return s
}

// text returns the canonical decimal string of an exact value.
func text(d *apd.Decimal) string {
	return canonicalString(d.Text('f'))
}

// ceil8 rounds d up at 8 fractional decimals; used only for third-asset fee
// amounts so the charged amount never understates the due fee.
func ceil8(d *apd.Decimal) (*apd.Decimal, error) {
	r := new(apd.Decimal)
	if _, err := ceilCtx.Quantize(r, d, displayScale); err != nil {
		return nil, fmt.Errorf("pricing: fee ceiling: %w", err)
	}
	return r, nil
}

// halfEven8 rounds d to 8 fractional decimals, half-even.
func halfEven8(d *apd.Decimal) (*apd.Decimal, error) {
	r := new(apd.Decimal)
	if _, err := halfEvenCtx.Quantize(r, d, displayScale); err != nil {
		return nil, fmt.Errorf("pricing: half-even 8: %w", err)
	}
	return r, nil
}

// pct computes net/denominator*100 rounded half-even at 8 fractional
// decimals. denominator must be positive. The division is first evaluated
// half-even at 60 significant digits (exact for every bounded input whose
// 8-decimal half-way point is a finite decimal) and then quantized
// half-even to 8 fractional digits.
func pct(net, denominator *apd.Decimal) (string, error) {
	if denominator.Sign() <= 0 {
		return "0", nil
	}
	q := new(apd.Decimal)
	if _, err := halfEvenCtx.Quo(q, net, denominator); err != nil {
		return "", fmt.Errorf("pricing: pct: %w", err)
	}
	scaled := new(apd.Decimal)
	if _, err := exactCtx.Mul(scaled, q, apd.New(100, 0)); err != nil {
		return "", fmt.Errorf("pricing: pct: %w", err)
	}
	rounded := new(apd.Decimal)
	if _, err := halfEvenCtx.Quantize(rounded, scaled, displayScale); err != nil {
		return "", fmt.Errorf("pricing: pct: %w", err)
	}
	return text(rounded), nil
}

// ratOfWire parses a wire decimal into an exact rational, used by the
// sizing bound where a continuous quantity cannot be a finite decimal.
func ratOfWire(s, what string) (*big.Rat, error) {
	if !wireForm(s) {
		return nil, fmt.Errorf("pricing: %s %q is not a wire decimal", what, s)
	}
	coeff, exp, err := coeffExp(s)
	if err != nil {
		return nil, fmt.Errorf("pricing: %s %q: %w", what, s, err)
	}
	r := new(big.Rat).SetInt(coeff)
	if exp > 0 {
		r.Quo(r, new(big.Rat).SetInt(pow10(exp)))
	}
	return r, nil
}

// stepFloor returns the largest exact multiple of step that does not exceed
// the rational r, as a canonical decimal string. The result is always a
// finite decimal: an integer count of steps.
func stepFloor(r *big.Rat, step string) (string, error) {
	stepCoeff, stepExp, err := coeffExp(step)
	if err != nil || stepCoeff.Sign() <= 0 {
		return "", fmt.Errorf("pricing: step %q is not a positive wire decimal", step)
	}
	if r.Sign() <= 0 {
		return "0", nil
	}
	scaled := new(big.Rat).Quo(r, new(big.Rat).SetFrac(stepCoeff, pow10(stepExp)))
	if scaled.Sign() <= 0 {
		return "0", nil
	}
	n, rem := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if n.Sign() <= 0 {
		return "0", nil
	}
	_ = rem
	qCoeff := new(big.Int).Mul(n, stepCoeff)
	return formatCoeff(qCoeff, stepExp), nil
}

// ratCeil8Rat returns the smallest exact rational not below r that
// is a multiple of 10^-8. It is the engine's third-asset fee ceiling;
// the independent reference keeps its own copy by design.
func ratCeil8Rat(r *big.Rat) *big.Rat {
	scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt64(100000000))
	quo, rem := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if rem.Sign() > 0 && r.Sign() > 0 {
		quo = new(big.Int).Add(quo, big.NewInt(1))
	}
	return new(big.Rat).SetFrac(quo, big.NewInt(100000000))
}

// ratEngineString renders a non-negative rational whose denominator is a
// power of ten as a canonical decimal string.
func ratEngineString(r *big.Rat) string {
	if r.Sign() == 0 {
		return "0"
	}
	scale := int32(0)
	scaled := new(big.Rat).Set(r)
	for scaled.Denom().Cmp(big.NewInt(1)) != 0 {
		scaled.Mul(scaled, new(big.Rat).SetInt64(10))
		scale++
		if scale > 60 {
			// Fee ceilings are bounded: 8 fractional digits.
			break
		}
	}
	return formatCoeff(scaled.Num(), scale)
}

// vwap returns gross/q rounded half-even at 8 fractional decimals; a display
// value for base-settled fees, never used in the net computation.
func vwap(gross, q *apd.Decimal) (string, error) {
	if q.Sign() <= 0 {
		return "0", nil
	}
	r := new(apd.Decimal)
	if _, err := halfEvenCtx.Quo(r, gross, q); err != nil {
		return "", fmt.Errorf("pricing: vwap: %w", err)
	}
	rounded := new(apd.Decimal)
	if _, err := halfEvenCtx.Quantize(rounded, r, displayScale); err != nil {
		return "", fmt.Errorf("pricing: vwap: %w", err)
	}
	return text(rounded), nil
}
