package main

import (
	"slices"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/loadprofile"
)

func loadProfile(t *testing.T) loadprofile.Profile {
	t.Helper()
	p, err := loadprofile.Load("../..", "../../qa/load/profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// good is a step within every rule.
func good() measured {
	pruned := int64(3)
	return measured{
		InputShare: ptr(0.995), APIWithinP95: ptr(0.99), RenderWithinP95: ptr(0.96), PlannedLogins: 1, TimedRenders: 1, Refused: ptr(0.0),
		BacklogAbove: 10 * time.Second, BacklogWindow: 0.25, Published: ptr(0.95), Samples: ptr(0.95), CurrentShare: ptr(0.95), CoverageExtra: 0.01, Merged: ptr(0.01),
		HeartbeatHole: 30 * time.Second, MemoryGrowth: ptr(0.1), Pruned: &pruned, ClientLag: 5 * time.Millisecond,
	}
}

func TestJudge(t *testing.T) {
	p := loadProfile(t)
	all := []string{kindFunctional, kindRamp, kindOverload, kindBurst, kindSoak}
	complete := []string{kindFunctional, kindRamp, kindSoak}
	for _, kind := range all {
		if f := judge(kind, p, good()); !passed(f) {
			t.Errorf("%s: a good step fails: %+v", kind, f)
		}
	}
	// Each case breaks one rule, which fails exactly the listed kinds of a
	// step and is only reported for the others.
	for _, tc := range []struct {
		rule  string
		spoil func(*measured)
		fails []string
	}{
		{"input_rate_min", func(m *measured) { m.InputShare = ptr(0.989) }, []string{kindRamp, kindSoak}},
		{"p95_ms api", func(m *measured) { m.APIWithinP95 = ptr(0.949) }, []string{kindRamp, kindSoak}},
		{"p95_ms api", func(m *measured) { m.APIWithinP95 = nil }, []string{kindRamp, kindSoak}},
		{"p95_ms render", func(m *measured) { m.RenderWithinP95 = ptr(0.949) }, []string{kindRamp, kindSoak}},
		{"p95_ms render", func(m *measured) { m.RenderWithinP95 = nil }, []string{kindRamp, kindSoak}},
		{"streams without samples", func(m *measured) { m.SilentStreams = 1 }, []string{kindFunctional, kindRamp, kindBurst, kindSoak}},
		{"timed revisions on the page", func(m *measured) { m.TimedRenders = 0 }, []string{kindFunctional}},
		{"REST errors", func(m *measured) { m.RESTErrors = 1 }, []string{kindFunctional}},
		{"requests refused by a limit", func(m *measured) { m.Refused = ptr(1.0) }, all},
		{"requests refused by a limit", func(m *measured) { m.Refused = nil }, all},
		{"shown revisions unknown to the bus", func(m *measured) { m.UnknownShown = 1 }, all},
		{"planned logins per account", func(m *measured) { m.PlannedLogins = 0 }, []string{kindFunctional}},
		{"invalid events", func(m *measured) { m.Invalid = 1 }, all},
		{"expired signals shown", func(m *measured) { m.ExpiredShown = 1 }, all},
		{"unexplained_drops", func(m *measured) { m.Unexplained = 1 }, all},
		{"merged_max", func(m *measured) { m.Merged = ptr(0.011) }, []string{kindRamp, kindSoak}},
		{"merged_max", func(m *measured) { m.Merged = nil }, []string{kindRamp, kindSoak}},
		{"backlog_age seconds above max", func(m *measured) { m.BacklogAbove = 11 * time.Second }, []string{kindRamp, kindBurst, kindSoak}},
		{"backlog_age.window_share_max", func(m *measured) { m.BacklogWindow = 0.26 }, []string{kindRamp, kindBurst, kindSoak}},
		{"samples_min published", func(m *measured) { m.Published = ptr(0.949) }, complete},
		{"samples_min published", func(m *measured) { m.Published = nil }, complete},
		{"samples_min", func(m *measured) { m.Samples = ptr(0.949) }, complete},
		{"samples_min", func(m *measured) { m.Samples = nil }, complete},
		{"current_share_min", func(m *measured) { m.CurrentShare = ptr(0.949) }, []string{kindOverload, kindBurst}},
		{"current_share_min", func(m *measured) { m.CurrentShare = nil }, []string{kindOverload, kindBurst}},
		{"cpu_free", func(m *measured) { m.CPUFree = 0 }, nil},
		{"coverage_loss_extra", func(m *measured) { m.CoverageExtra = 0.011 }, []string{kindSoak}},
		{"heartbeat_hole_max seconds", func(m *measured) { m.HeartbeatHole = 31 * time.Second }, all},
		{"restarts", func(m *measured) { m.Restarts = 1 }, all},
		{"memory_growth_max", func(m *measured) { m.MemoryGrowth = ptr(0.11) }, []string{kindSoak}},
		{"memory_growth_max", func(m *measured) { m.MemoryGrowth = nil }, []string{kindSoak}},
		{"pruning_seen", func(m *measured) { m.Pruned = new(int64) }, []string{kindSoak}},
		{"pruning_seen", func(m *measured) { m.Pruned = nil }, []string{kindSoak}},
		{"own delay of the client, ms", func(m *measured) { m.ClientLag = 51 * time.Millisecond }, []string{kindRamp, kindBurst, kindSoak}},
		{"bus messages missed by the client", func(m *measured) { m.BusMissed = 1 }, []string{kindFunctional, kindRamp, kindBurst, kindSoak}},
	} {
		for _, kind := range all {
			m := good()
			tc.spoil(&m)
			var failed []string
			for _, f := range judge(kind, p, m) {
				if f.Verdict == fail {
					failed = append(failed, f.Rule)
				}
			}
			var want []string
			if slices.Contains(tc.fails, kind) {
				want = []string{tc.rule}
			}
			if !slices.Equal(failed, want) {
				t.Errorf("%s spoilt in a %s step: %q fail, want %q", tc.rule, kind, failed, want)
			}
		}
	}
}
