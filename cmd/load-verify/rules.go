package main

import (
	"math"
	"slices"
	"time"

	"github.com/mioxin/arb-info/internal/loadprofile"
)

// The kinds of a step. The soak has its rules here, but no mode of its own
// yet.
const (
	kindFunctional = "functional"
	kindRamp       = "ramp"
	kindOverload   = "overload"
	kindBurst      = "burst"
	kindSoak       = "soak"
)

// Verdicts of a rule.
const (
	pass     = "pass"
	fail     = "fail"
	reported = "reported" // the kind of step is not judged by this rule
)

const (
	// p95 of a latency within a bound is the same as this share of the
	// samples within it, which the histogram knows exactly.
	p95Share = 0.95
	// clientLagMax bounds the client's own delay, 99 of 100 times. Above it
	// the client was part of what it measured.
	clientLagMax = 50 * time.Millisecond
)

// measured is what the rules judge. A nil pointer was not measured, which
// fails a rule that judges the step.
type measured struct {
	InputShare *float64 // achieved of the nominal input

	APIWithinP95    *float64 // share of the events within rules.p95_ms
	RenderWithinP95 *float64

	SilentStreams int64 // streams, without the slow ones, that timed no current event or ended without a state
	TimedRenders  int64
	RESTErrors    int64
	PlannedLogins int64 // the fewest of any account
	Invalid       int64 // events that contradict the ones before, or the clock
	ExpiredShown  int64
	UnknownShown  int64 // revisions on the page that never were on the bus

	BookDrops   int64    // book states the engines had no room for
	Unexplained int64    // other losses without a recorded gap
	Merged      *float64 // share of book states merged with a newer one; not judged until the engines count it

	BacklogAbove  time.Duration // longest time a consumer's age was above the maximum
	BacklogWindow float64       // largest age as a share of the time the stream keeps messages

	Published     *float64 // share of the expected signals that the engines published
	Samples       *float64 // lowest share of the expected samples of API, REST and render, in the window or an hour
	CurrentShare  *float64 // share of the expected current signals in the REST answers
	CPUFree       float64  // of the system's threads
	CoverageExtra float64  // share of time without a usable book above the expected
	HeartbeatHole time.Duration
	Restarts      int64
	MemoryGrowth  *float64
	Pruned        *int64

	ClientLag time.Duration
	BusMissed int64 // messages the observer of the bus was too slow for or could not read
}

// finding is one rule applied to one step.
type finding struct {
	Rule    string   `json:"rule"`
	Value   *float64 `json:"value"` // null: not measured
	Limit   string   `json:"limit"`
	Verdict string   `json:"verdict"`
}

// judge applies the pass rules of docs/operations/targets.md to a step.
func judge(kind string, p loadprofile.Profile, m measured) []finding {
	r := p.Rules
	var out []finding
	add := func(rule string, value *float64, atLeast bool, limit float64, kinds ...string) {
		f := finding{Rule: rule, Value: value, Verdict: reported, Limit: "at most " + number(limit)}
		if atLeast {
			f.Limit = "at least " + number(limit)
		}
		if slices.Contains(kinds, kind) {
			f.Verdict = fail
			if value != nil && !math.IsNaN(*value) && (atLeast && *value >= limit || !atLeast && *value <= limit) {
				f.Verdict = pass
			}
		}
		out = append(out, f)
	}
	atLeast := func(rule string, value *float64, limit float64, kinds ...string) {
		add(rule, value, true, limit, kinds...)
	}
	atMost := func(rule string, value, limit float64, kinds ...string) { add(rule, &value, false, limit, kinds...) }
	steady := []string{kindRamp, kindSoak}
	timed := []string{kindRamp, kindSoak, kindBurst}
	correct := []string{kindFunctional, kindRamp, kindSoak, kindBurst}
	every := append(slices.Clone(correct), kindOverload)
	complete := []string{kindFunctional, kindRamp, kindSoak} // the input gives a known number of signals

	atLeast("input_rate_min", m.InputShare, r.InputRateMin, steady...)
	atLeast("p95_ms api", m.APIWithinP95, p95Share, steady...)
	atLeast("p95_ms render", m.RenderWithinP95, p95Share, steady...)
	atMost("streams without samples", float64(m.SilentStreams), 0, correct...)
	atLeast("timed revisions on the page", ptr(float64(m.TimedRenders)), 1, kindFunctional)
	atMost("REST errors", float64(m.RESTErrors), 0, kindFunctional)
	atLeast("planned logins per account", ptr(float64(m.PlannedLogins)), 1, kindFunctional)
	atMost("invalid events", float64(m.Invalid), 0, every...)
	atMost("expired signals shown", float64(m.ExpiredShown), 0, every...)
	atMost("shown revisions unknown to the bus", float64(m.UnknownShown), 0, every...)
	// A burst and an overload declare that the engines drop books. Those
	// drops are counted; every other loss is still unexplained.
	atMost("dropped books", float64(m.BookDrops), float64(r.UnexplainedDrops), append([]string{kindFunctional}, steady...)...)
	atMost("unexplained_drops", float64(m.Unexplained), float64(r.UnexplainedDrops), every...)
	var merging []string
	if m.Merged != nil {
		merging = steady
	}
	add("merged_max", m.Merged, false, r.MergedMax, merging...)
	atMost("backlog_age seconds above max", m.BacklogAbove.Seconds(), r.BacklogAge.Tolerated.Seconds(), timed...)
	atMost("backlog_age.window_share_max", m.BacklogWindow, r.BacklogAge.WindowShareMax, timed...)
	// The latency rules see only what arrived; these see what is missing.
	atLeast("samples_min published", m.Published, r.SamplesMin, complete...)
	atLeast("samples_min", m.Samples, r.SamplesMin, complete...)
	// Withdrawing signals is a collapse, not a way to degrade.
	atLeast("current_share_min", m.CurrentShare, r.CurrentShareMin, kindOverload, kindBurst)
	atLeast("cpu_free", &m.CPUFree, p.Ramp.CPUFree) // part of the goal, not of a verdict
	atMost("coverage_loss_extra", m.CoverageExtra, r.CoverageLossExtra, kindSoak)
	atMost("heartbeat_hole_max seconds", m.HeartbeatHole.Seconds(), r.HeartbeatHoleMax.Seconds(), every...)
	atMost("restarts", float64(m.Restarts), float64(r.Restarts), every...)
	add("memory_growth_max", m.MemoryGrowth, false, r.MemoryGrowthMax, kindSoak)
	if r.PruningSeen {
		var pruned *float64
		if m.Pruned != nil {
			n := float64(*m.Pruned)
			pruned = &n
		}
		atLeast("pruning_seen", pruned, 1, kindSoak)
	}
	atMost("own delay of the client, ms", float64(m.ClientLag.Milliseconds()), float64(clientLagMax.Milliseconds()), timed...)
	atMost("bus messages missed by the client", float64(m.BusMissed), 0, correct...)
	return out
}

func passed(findings []finding) bool {
	return !slices.ContainsFunc(findings, func(f finding) bool { return f.Verdict == fail })
}
