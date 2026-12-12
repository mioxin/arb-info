package pricing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
)

// Case is one recorded pricing fixture: a request and the complete
// expected result, independently computed and byte-compared.
type Case struct {
	Name     string          `json:"name"`
	Request  Request         `json:"request"`
	Expected json.RawMessage `json:"expected"`
}

// LoadCase reads and validates one fixture case file. The path must stay
// inside its directory; there is no network access anywhere in pricing.
func LoadCase(path string) (Case, error) {
	clean := filepath.Clean(path)
	raw, err := os.ReadFile(clean)
	if err != nil {
		return Case{}, fmt.Errorf("pricing: read case: %w", err)
	}
	var c Case
	if err := json.Unmarshal(raw, &c); err != nil {
		return Case{}, fmt.Errorf("pricing: case %s: %w", clean, err)
	}
	if c.Name == "" {
		return Case{}, fmt.Errorf("pricing: case %s: name is required", clean)
	}
	if len(c.Expected) == 0 {
		return Case{}, fmt.Errorf("pricing: case %s: expected result is required", clean)
	}
	if _, err := Execute(c.Request); err != nil {
		return Case{}, fmt.Errorf("pricing: case %s: request: %w", c.Name, err)
	}
	return c, nil
}

// Diff executes the case and returns nil when the full result matches the
// recorded expectation exactly (as JSON trees, so a typo'd or missing
// expectation field is a failure, not a silent pass).
func (c Case) Diff() (Result, string, error) {
	actual, err := Execute(c.Request)
	if err != nil {
		return actual, "", err
	}
	var actualTree, expectedTree any
	rawActual, err := json.Marshal(actual)
	if err != nil {
		return actual, "", fmt.Errorf("pricing: marshal actual: %w", err)
	}
	// Numbers decode as json.Number strings: two integers that only a
	// float64 would collapse (9007199254740992 vs 9007199254740993)
	// must compare unequal.
	decActual := json.NewDecoder(bytes.NewReader(rawActual))
	decActual.UseNumber()
	if err := decActual.Decode(&actualTree); err != nil {
		return actual, "", fmt.Errorf("pricing: decode actual: %w", err)
	}
	decExpected := json.NewDecoder(bytes.NewReader(c.Expected))
	decExpected.UseNumber()
	if err := decExpected.Decode(&expectedTree); err != nil {
		return actual, "", fmt.Errorf("pricing: decode expected: %w", err)
	}
	if !jsonEqual(actualTree, expectedTree) {
		return actual, firstDifference(actualTree, expectedTree, ""), nil
	}
	return actual, "", nil
}

// jsonEqual compares decoded JSON values with exact scalar equality.
// Numbers were decoded as json.Number strings and compare as exact
// rationals: 1 and 1.0 are the same value, while integers that only a
// float64 would collapse (9007199254740992 vs 9007199254740993) stay
// unequal.
func jsonEqual(a, b any) bool {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			bvv, ok := bv[k]
			if !ok || !jsonEqual(v, bvv) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		ra, okA := new(big.Rat).SetString(av.String())
		rb, okB := new(big.Rat).SetString(bv.String())
		if !okA || !okB {
			return av == bv
		}
		return ra.Cmp(rb) == 0
	default:
		return a == b
	}
}

// firstDifference names the first differing field for a precise report.
func firstDifference(a, b any, path string) string {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return path + ": expected object"
		}
		for k, v := range av {
			p := path + "." + k
			bvv, ok := bv[k]
			if !ok {
				return p + ": missing in expectation"
			}
			if d := firstDifference(v, bvv, p); d != "" {
				return d
			}
		}
		for k := range bv {
			if _, ok := av[k]; !ok {
				return path + "." + k + ": unexpected in expectation"
			}
		}
		return ""
	case []any:
		bv, ok := b.([]any)
		if !ok {
			return path + ": expected array"
		}
		if len(av) != len(bv) {
			return fmt.Sprintf("%s: length %d want %d", path, len(av), len(bv))
		}
		for i := range av {
			if d := firstDifference(av[i], bv[i], fmt.Sprintf("%s[%d]", path, i)); d != "" {
				return d
			}
		}
		return ""
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return fmt.Sprintf("%s: expected a number", path)
		}
		if !jsonEqual(a, b) {
			return fmt.Sprintf("%s: got %s want %s", path, av.String(), bv.String())
		}
		return ""
	default:
		if a != b {
			return fmt.Sprintf("%s: got %v want %v", path, a, b)
		}
		return ""
	}
}
