package main

import (
	"testing"
	"time"
)

func TestHistogram(t *testing.T) {
	h := newHistogram(400, 800)
	if h.within(800) != 0 || h.quantile(0.95) != 0 {
		t.Error("an empty histogram has a share or a quantile")
	}
	for _, d := range []time.Duration{
		10 * time.Millisecond, 400 * time.Millisecond, // the bound belongs to its bucket
		400*time.Millisecond + time.Microsecond, 800 * time.Millisecond, 801 * time.Millisecond,
	} {
		h.add(d)
	}
	if got := h.within(400); got != 0.4 {
		t.Errorf("within 400 ms: %v, want 0.4", got)
	}
	if got := h.within(800); got != 0.8 {
		t.Errorf("within 800 ms: %v, want 0.8", got)
	}
	if got := h.quantile(0.5); got != 600 {
		t.Errorf("p50 is at most %v, want the bucket bound 600", got)
	}
	if got := h.quantile(0.95); got != 801 {
		t.Errorf("p95 is at most %v, want the largest sample, 801", got)
	}

	sum := newHistogram(400, 800)
	sum.add(400 * time.Second) // beyond every bound
	sum.merge(h)
	if sum.n != 6 || sum.max != 400*time.Second || sum.quantile(1) != 400_000 {
		t.Errorf("merged: %d samples, max %v, p100 %v", sum.n, sum.max, sum.quantile(1))
	}
}
