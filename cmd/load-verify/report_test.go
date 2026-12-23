package main

import (
	"strings"
	"testing"
	"time"
)

func TestLowestShare(t *testing.T) {
	hour := func(seconds float64, api, rest, render float64) hourSlice {
		return hourSlice{Seconds: seconds, APIShare: &api, RESTShare: &rest, RenderShare: &render}
	}
	day := []hourSlice{
		hour(30, 0.1, 0.1, 0.1), // too short to say anything
		hour(3600, 0.99, 1, 0.97),
		hour(3600, 0.96, 1, 0.98),
	}
	if got := lowestShare(day, 2*time.Hour); got == nil || *got != 0.96 {
		t.Errorf("lowest share of a long window: %v, want 0.96", got)
	}
	short := []hourSlice{hour(20, 0.5, 1, 1), hour(100, 0.9, 1, 1)}
	if got := lowestShare(short, 2*time.Minute); got == nil || *got != 0.9 {
		t.Errorf("lowest share of a short window: %v, want 0.9 of its longer part", got)
	}
	if got := lowestShare([]hourSlice{{Seconds: 3600}}, time.Hour); got != nil {
		t.Errorf("a burst has the share %v, want none", *got)
	}
}

func TestVerdict(t *testing.T) {
	steps := []stepResult{{Passed: true}, {Passed: false}, {Passed: true}}
	ceiling := func(repeated int) *ceilingResult {
		return &ceilingResult{UpdatesPerS: 4, Repeated: repeated, Repeats: 3}
	}
	for name, tc := range map[string]struct {
		r      results
		failed bool
	}{
		"a step failed":                {results{Mode: kindBurst, Steps: steps}, true},
		"every step passed":            {results{Mode: kindBurst, Steps: steps[:1]}, false},
		"a ramp fails above its limit": {results{Mode: kindRamp, Steps: steps, Ceiling: ceiling(3)}, false},
		"the ceiling did not hold":     {results{Mode: kindRamp, Steps: steps, Ceiling: ceiling(2)}, true},
	} {
		if err := tc.r.verdict(); (err != nil) != tc.failed {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDiskGuard(t *testing.T) {
	s := &stand{evidence: t.TempDir()}
	if err := s.checkDisk(); err != nil {
		t.Errorf("without a limit: %v", err)
	}
	s.minFreeBytes = 1 << 62
	if err := s.checkDisk(); err == nil || !strings.Contains(err.Error(), "the run stops") {
		t.Errorf("with an impossible limit: %v", err)
	}
}
