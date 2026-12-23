package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mioxin/arb-info/internal/loadprofile"
)

func TestClimb(t *testing.T) {
	broken := errors.New("a service ended")
	ramp := loadprofile.Ramp{UpdatesPerS: []int{2, 3, 4, 5}, RepeatLast: 2, Goal: 4, CPUFree: 0.3}
	for name, tc := range map[string]struct {
		failed []string         // steps that do not pass
		errs   map[string]error // steps that end with an error
		free   map[string]float64
		steps  []string
		want   *ceilingResult
		err    string
	}{
		"every step holds": {
			steps: []string{"ramp-2", "ramp-3", "ramp-4", "ramp-5", "ramp-5-repeat-1", "ramp-5-repeat-2"},
			want:  &ceilingResult{UpdatesPerS: 5, Repeats: 2, CPUFree: 0.4, GoalMet: true},
		},
		"below the goal": {
			failed: []string{"ramp-4"},
			steps:  []string{"ramp-2", "ramp-3", "ramp-4", "ramp-3-repeat-1", "ramp-3-repeat-2"},
			want:   &ceilingResult{UpdatesPerS: 3, Repeats: 2, CPUFree: 0.4},
		},
		"too little CPU for the goal": {
			failed: []string{"ramp-5"},
			free:   map[string]float64{"ramp-4-repeat-2": 0.29},
			steps:  []string{"ramp-2", "ramp-3", "ramp-4", "ramp-5", "ramp-4-repeat-1", "ramp-4-repeat-2"},
			want:   &ceilingResult{UpdatesPerS: 4, Repeats: 2, CPUFree: 0.29},
		},
		"a repeat fails": {
			failed: []string{"ramp-4", "ramp-3-repeat-1"},
			steps:  []string{"ramp-2", "ramp-3", "ramp-4", "ramp-3-repeat-1", "ramp-2-repeat-1", "ramp-2-repeat-2"},
			want:   &ceilingResult{UpdatesPerS: 2, Repeats: 2, CPUFree: 0.4},
		},
		"no step holds": {
			failed: []string{"ramp-4", "ramp-3-repeat-2", "ramp-2-repeat-1"},
			steps:  []string{"ramp-2", "ramp-3", "ramp-4", "ramp-3-repeat-1", "ramp-3-repeat-2", "ramp-2-repeat-1"},
			err:    "no step held all its repeats",
		},
		"the lowest step fails": {
			failed: []string{"ramp-2"},
			steps:  []string{"ramp-2", "ramp-3"},
			err:    "failed at its lowest step, 2 updates/s",
		},
		"the lowest step is not ready": {
			errs:  map[string]error{"ramp-2": errNotReady},
			steps: []string{"ramp-2"},
			err:   "not ready",
		},
		"a high step is not ready": {
			errs:  map[string]error{"ramp-4": errNotReady},
			steps: []string{"ramp-2", "ramp-3", "ramp-4", "ramp-3-repeat-1", "ramp-3-repeat-2"},
			want:  &ceilingResult{UpdatesPerS: 3, Repeats: 2, CPUFree: 0.4},
		},
		"a high step breaks the stand": {
			errs:  map[string]error{"ramp-4": broken},
			steps: []string{"ramp-2", "ramp-3", "ramp-4"},
			err:   "a service ended; the highest step that passed, 3 updates/s, was not repeated",
		},
		"a repeat breaks the stand": {
			failed: []string{"ramp-4"},
			errs:   map[string]error{"ramp-3-repeat-2": broken},
			steps:  []string{"ramp-2", "ramp-3", "ramp-4", "ramp-3-repeat-1", "ramp-3-repeat-2"},
			err:    "a service ended",
		},
	} {
		var steps []string
		got, err := climb(ramp, func(name string, rate int) (stepResult, error) {
			steps = append(steps, name)
			res := stepResult{UpdatesPerS: rate, CPUFree: 0.4}
			if free, ok := tc.free[name]; ok {
				res.CPUFree = free
			}
			res.Passed = tc.errs[name] == nil && !slices.Contains(tc.failed, name)
			return res, tc.errs[name]
		})
		if !slices.Equal(steps, tc.steps) {
			t.Errorf("%s: steps %v, want %v", name, steps, tc.steps)
		}
		if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("%s: ceiling %+v, want %+v", name, got, tc.want)
		}
		if (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: error %v, want %q", name, err, tc.err)
		}
	}
}
