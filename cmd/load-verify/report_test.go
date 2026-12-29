package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/topology"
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
	for name, tc := range map[string]struct {
		r      results
		failed bool
	}{
		"a step failed":                {results{Mode: kindBurst, Steps: steps}, true},
		"every step passed":            {results{Mode: kindBurst, Steps: steps[:1]}, false},
		"a ramp fails above its limit": {results{Mode: kindRamp, Steps: steps, Ceiling: &ceilingResult{UpdatesPerS: 4, Repeats: 3}}, false},
		"a ramp without a ceiling":     {results{Mode: kindRamp, Steps: steps[:1]}, true},
	} {
		if err := tc.r.verdict(); (err != nil) != tc.failed {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestResultsNameTheInput(t *testing.T) {
	p := loadProfile(t)
	for mode, tc := range map[string]struct {
		p    loadprofile.Profile
		want string
	}{
		kindRamp:       {p, "input: 10 assets, 40 markets, 30 % of the assets with an opportunity\n"},
		kindFunctional: {p.ForFunctional(), "input: 5 assets, 20 markets, 40 % of the assets with an opportunity; the smaller input of a functional run\n"},
	} {
		dir := t.TempDir()
		if err := newResults(dir, tc.p, mode, false).write(); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "summary.txt")); err != nil || !strings.Contains(string(got), tc.want) {
			t.Errorf("%s: %v, %q, want %q in it", mode, err, got, tc.want)
		}
	}
}

func TestDiskGuard(t *testing.T) {
	dir := t.TempDir()
	s := &stand{settings: settings{disks: []string{dir}}}
	if err := s.checkDisk(); err != nil {
		t.Errorf("without a limit: %v", err)
	}
	s.minFreeBytes = 1 << 62
	if err := s.checkDisk(); err == nil || !strings.Contains(err.Error(), "the run stops") {
		t.Errorf("with an impossible limit: %v", err)
	}
	s.minFreeBytes = 0
	s.disks = append(s.disks, filepath.Join(dir, "absent"))
	if err := s.checkDisk(); err == nil {
		t.Error("the second disk is not checked")
	}
}

// fullWindow is a step in which everything expected arrived.
func fullWindow(t *testing.T, kind string, from time.Time, length time.Duration) (*runner, stepPlan, window) {
	t.Helper()
	p := loadProfile(t)
	plan := stepPlan{name: kind, kind: kind, rate: p.Ramp.Floor, length: length}
	to, expected := from.Add(length), p.Expect(plan.rate)
	accounts := make([]*account, p.Clients.WebSocket/p.Clients.PerAccount)
	views := []topology.View{{PresetVersion: "p", RequestedQuote: "100"}}
	c := newClient("", p, accounts, views, time.Hour)
	page := &browser{renders: newRenders(nil, p.Rules.ReportShareMS, p.Rules.P95MS)}
	// every hour of the clock in the window gets its part
	for at := from; at.Before(to); {
		next := at.Truncate(time.Hour).Add(time.Hour)
		if next.After(to) {
			next = to
		}
		seconds, hour := next.Sub(at).Seconds(), at.Unix()/3600
		for _, s := range c.streams {
			n := int64(expected.UpsertsPerS * seconds)
			fill(s.follower.latencies.Total, n)
			fill(s.follower.latencies.hour(hour), n)
			ev := &s.follower.events
			ev.Upserts, ev.Timed, ev.TimedCurrent = ev.Upserts+n, ev.Timed+n, ev.TimedCurrent+n
		}
		n := int64(expected.RendersPerS * seconds)
		page.renders.Timed += n
		fill(page.renders.Latency, n)
		page.renders.Hours[hour] = newHistogram(p.Rules.ReportShareMS, p.Rules.P95MS)
		fill(page.renders.Hours[hour], n)
		c.rest.Hours[hour] = int64(seconds)
		at = next
	}
	for at := from; at.Before(to); at = at.Add(p.Clients.RestEvery) {
		c.rest.Answers++
		c.rest.polls = append(c.rest.polls, poll{at, expected.SignalsPerView})
	}
	for _, s := range c.streams {
		s.holes = []hole{{from, from.Add(time.Millisecond), holeRelogin}}
	}
	nominal := expected.InputPerS * length.Seconds()
	if kind == kindBurst {
		nominal = p.BurstInput(plan.rate, from, to)
	}
	stream := &jetstream.StreamInfo{Config: jetstream.StreamConfig{MaxAge: time.Hour}}
	r := &runner{profile: p, results: &results{SystemThreads: 4}}
	return r, plan, window{
		from: from, to: to, client: c, page: page, sampler: &sampler{idle: &consumption{}},
		before: counters{Stream: stream, Refused: map[string]float64{"requests": 2}},
		after:  counters{Stream: stream, Refused: map[string]float64{"requests": 2}, Published: int64(nominal)},
		views:  map[topology.View]published{views[0]: {Upserts: int64(expected.UpsertsPerS * length.Seconds())}},
	}
}

// fill adds samples of the lowest bucket.
func fill(h *histogram, n int64) { h.counts[0], h.n = h.counts[0]+n, h.n+n }

// drain takes a share of the samples away.
func drain(h *histogram, share float64) {
	n := int64(float64(h.n) * share)
	h.counts[0], h.n = h.counts[0]-n, h.n-n
}

func TestCollectJudgesWhatIsMissing(t *testing.T) {
	// A full hour, at which a burst starts too.
	hour := time.Unix(1_800_000_000, 0)
	const step, burst = 10 * time.Minute, 40 * time.Minute
	allExpired := func(w *window) {
		for _, s := range w.client.streams {
			s.follower.events.TimedCurrent, s.follower.events.LateExpired = 0, s.follower.events.Upserts
		}
	}
	for name, tc := range map[string]struct {
		kind   string
		from   time.Time
		length time.Duration
		spoil  func(*window)
		fails  []string
	}{
		"complete functional": {kindFunctional, hour, step, func(*window) {}, nil},
		"complete ramp step":  {kindRamp, hour, step, func(*window) {}, nil},
		"complete overload":   {kindOverload, hour, step, func(*window) {}, nil},
		"complete burst":      {kindBurst, hour, burst, func(*window) {}, nil},
		"the engines publish half": {kindRamp, hour, step, func(w *window) {
			for v, p := range w.views {
				w.views[v] = published{Upserts: p.Upserts / 2}
			}
		}, []string{"samples_min published"}},
		"the engines merge 2 %": {kindRamp, hour, step, func(w *window) {
			w.before.Merged, w.after.Merged = 100, 100+w.after.Published/50
		}, []string{"merged_max"}},
		"the streams bring half": {kindRamp, hour, step, func(w *window) {
			for _, s := range w.client.streams {
				drain(s.follower.latencies.Total, 0.5)
				drain(s.follower.latencies.hour(hour.Unix()/3600), 0.5)
			}
		}, []string{"samples_min"}},
		"nothing in a short part of an hour": {kindRamp, hour.Add(-6 * time.Minute), step, func(w *window) {
			for _, s := range w.client.streams {
				drain(s.follower.latencies.Total, 0.4)
				drain(s.follower.latencies.hour(hour.Unix()/3600), 1)
			}
		}, []string{"samples_min"}},
		"every REST request fails": {kindRamp, hour, step, func(w *window) {
			w.client.rest = restResult{Age: newHistogram(400, 800), Hours: map[int64]int64{}, Errors: 600}
		}, []string{"samples_min"}},
		"a REST request fails": {kindFunctional, hour, step, func(w *window) { w.client.rest.Errors = 1 }, []string{"REST errors"}},
		"the page times nothing": {kindFunctional, hour, step, func(w *window) {
			w.page.renders = newRenders(nil, 400, 800)
		}, []string{"timed revisions on the page", "samples_min"}},
		"one signal of the expected 18": {kindOverload, hour, step, func(w *window) {
			for i := range w.client.rest.polls {
				w.client.rest.polls[i].current = 1
			}
		}, []string{"current_share_min"}},
		"a burst that shows only expired signals": {kindBurst, hour, burst, func(w *window) {
			allExpired(w)
			w.client.rest.polls = nil
		}, []string{"streams without samples", "current_share_min"}},
		"a burst that recovers in time": {kindBurst, hour, burst, func(w *window) {
			for i := range w.client.rest.polls {
				if at := w.client.rest.polls[i].due.Sub(hour) % (30 * time.Minute); at < 2*time.Minute {
					w.client.rest.polls[i].current = 0
				}
			}
		}, nil},
		"a login is refused before the window": {kindRamp, hour, step, func(w *window) {
			w.after.Refused = map[string]float64{"requests": 2, "password_checks": 1}
		}, []string{"requests refused by a limit"}},
		"a revision the bus never had": {kindRamp, hour, step, func(w *window) { w.page.renders.Unknown = 1 },
			[]string{"shown revisions unknown to the bus"}},
	} {
		r, plan, w := fullWindow(t, tc.kind, tc.from, tc.length)
		tc.spoil(&w)
		res := r.collect(plan, w)
		var failed []string
		for _, f := range res.Findings {
			if f.Verdict == fail {
				failed = append(failed, f.Rule)
			}
		}
		if !slices.Equal(failed, tc.fails) {
			t.Errorf("%s: %q fail, want %q", name, failed, tc.fails)
		}
	}
}
