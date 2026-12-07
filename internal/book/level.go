// Package book maintains a normalized limit-order-book state from a venue's
// snapshot and depth-delta stream, following the recovery rules recorded in
// catalog.yaml for the Binance spot diff-depth channel: buffer deltas while a
// REST snapshot is in flight, discard deltas ending at or before the snapshot's
// lastUpdateId, bridge lastUpdateId+1 inside [U,u], and invalidate on a gap.
package book

import (
	"fmt"
	"regexp"
	"strings"
)

// wirePattern is the exact decimal form shared by the v1 contracts:
// no leading zeros, optional fraction, no exponent.
var wirePattern = regexp.MustCompile(`^(0|[1-9][0-9]*)([.][0-9]+)?$`)

// Level is one aggregated price level. Price is positive. Quantity may be "0"
// on a wire delta, which deletes the level; emitted states never carry zero.
type Level struct {
	Price    string `json:"price"`
	Quantity string `json:"quantity"`
}

func validateLevel(l Level, side string, positiveQuantity bool) error {
	if !wirePattern.MatchString(l.Price) || !wirePattern.MatchString(l.Quantity) {
		return fmt.Errorf("book: malformed %s level %q/%q", side, l.Price, l.Quantity)
	}
	if isZero(l.Price) {
		return fmt.Errorf("book: %s price must be positive, got %q", side, l.Price)
	}
	if positiveQuantity && isZero(l.Quantity) {
		return fmt.Errorf("book: %s snapshot quantity must be positive, got %q", side, l.Quantity)
	}
	return nil
}

func validateSide(levels []Level, side string, positiveQuantity bool) error {
	for _, l := range levels {
		if err := validateLevel(l, side, positiveQuantity); err != nil {
			return err
		}
	}
	return nil
}

// canonicalPrice reduces equivalent decimal spellings ("90.00", "90.0",
// "90") to one exact identity so updates and deletes cannot fork a level.
func canonicalPrice(s string) string {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		frac := strings.TrimRight(s[i+1:], "0")
		if frac == "" {
			return s[:i]
		}
		return s[:i+1] + frac
	}
	return s
}

// isZero reports whether a validated decimal string equals zero.
func isZero(s string) bool {
	intPart, frac := splitDec(s)
	return intPart == "0" && strings.Trim(frac, "0") == ""
}

// compareDec compares two validated non-negative decimal strings exactly:
// no float conversion, so price ordering keeps full wire precision.
func compareDec(a, b string) int {
	ai, af := splitDec(a)
	bi, bf := splitDec(b)
	if len(ai) != len(bi) {
		if len(ai) < len(bi) {
			return -1
		}
		return 1
	}
	if c := strings.Compare(ai, bi); c != 0 {
		return c
	}
	af, bf = pad(af, bf)
	return strings.Compare(af, bf)
}

func splitDec(s string) (string, string) {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return s, ""
}

func pad(a, b string) (string, string) {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	return a + strings.Repeat("0", n-len(a)), b + strings.Repeat("0", n-len(b))
}
