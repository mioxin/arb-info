package main

import (
	"encoding/json"
	"slices"
	"time"
)

// commonBounds are the bucket bounds of every histogram, in milliseconds.
var commonBounds = []int64{5, 10, 25, 50, 100, 200, 300, 600, 1000, 1500, 2000, 3000, 5000, 10_000, 30_000, 60_000, 120_000, 300_000}

// histogram counts durations in buckets. A sample belongs to the first
// bucket whose bound it does not exceed, so the share of samples within a
// bound is exact. A quantile is only known to lie within its bucket.
type histogram struct {
	bounds []int64 // ms, ascending; one more bucket holds the rest
	counts []int64
	n      int64
	max    time.Duration
}

// newHistogram adds the bounds that decide a rule to the common ones.
func newHistogram(exact ...int64) *histogram {
	bounds := append(slices.Clone(commonBounds), exact...)
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)
	return &histogram{bounds: bounds, counts: make([]int64, len(bounds)+1)}
}

func (h *histogram) add(d time.Duration) {
	i := 0
	for i < len(h.bounds) && d > time.Duration(h.bounds[i])*time.Millisecond {
		i++
	}
	h.counts[i]++
	h.n++
	h.max = max(h.max, d)
}

// merge adds the samples of o, which must have the same bounds.
func (h *histogram) merge(o *histogram) {
	for i, c := range o.counts {
		h.counts[i] += c
	}
	h.n += o.n
	h.max = max(h.max, o.max)
}

// within is the share of the samples up to ms, which must be a bound.
func (h *histogram) within(ms int64) float64 {
	i := slices.Index(h.bounds, ms)
	if i < 0 {
		panic("load-verify: the histogram has no such bound")
	}
	if h.n == 0 {
		return 0
	}
	var sum int64
	for _, c := range h.counts[:i+1] {
		sum += c
	}
	return float64(sum) / float64(h.n)
}

// quantile is the upper bound of the bucket that holds the quantile q, and
// the largest sample when that is lower. It is 0 without samples.
func (h *histogram) quantile(q float64) float64 {
	largest := float64(h.max.Microseconds()) / 1000
	var sum int64
	for i, c := range h.counts {
		if sum += c; h.n > 0 && float64(sum) >= q*float64(h.n) {
			if i == len(h.bounds) {
				break
			}
			return min(float64(h.bounds[i]), largest)
		}
	}
	return largest
}

func (h *histogram) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"samples": h.n, "max_ms": float64(h.max.Microseconds()) / 1000,
		"p50_ms_at_most": h.quantile(0.5), "p95_ms_at_most": h.quantile(0.95), "p99_ms_at_most": h.quantile(0.99),
		"bounds_ms": h.bounds, "counts": h.counts,
	})
}
