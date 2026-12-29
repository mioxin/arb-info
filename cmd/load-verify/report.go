package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/topology"
)

// minSlice is the shortest part of an hour whose share of the expected
// samples is judged on its own.
const minSlice = 10 * time.Minute

// results is result.json. The environment of the run is in environment.json
// next to it.
type results struct {
	Mode  string `json:"mode"`
	Label string `json:"label"`
	// Pinned: the system and the clients ran on threads of their own.
	Pinned        bool `json:"pinned"`
	SystemThreads int  `json:"system_threads"`
	// Offered is the size of the input. A functional run has a smaller one.
	Offered offered `json:"offered"`
	// Ceiling of a ramp is null until a step has held all its repeats.
	Ceiling *ceilingResult `json:"ceiling"`
	Steps   []stepResult   `json:"steps"`
	// NotMeasured names what a reader could miss, with the reason.
	NotMeasured []string `json:"not_measured"`

	dir string
}

type offered struct {
	Assets           int     `json:"assets"`
	Markets          int     `json:"markets"`
	OpportunityShare float64 `json:"opportunity_share"`
}

// ceilingResult is the highest step that passed and held all its repeats.
type ceilingResult struct {
	UpdatesPerS int     `json:"updates_per_s"`
	Repeats     int     `json:"repeats"`
	CPUFree     float64 `json:"system_cpu_free"` // the least of the step and its repeats
	// GoalMet: the ceiling reaches ramp.goal with ramp.cpu_free left.
	GoalMet bool `json:"goal_met"`
}

func newResults(dir string, p loadprofile.Profile, mode string, pinned bool) *results {
	in := p.Input
	size := offered{Assets: in.Assets, Markets: in.Assets * len(in.Venues), OpportunityShare: in.Opportunity.Share}
	r := &results{Mode: mode, Label: p.Label, Pinned: pinned, SystemThreads: runtime.NumCPU(), Offered: size, dir: dir, NotMeasured: []string{
		"time from the exchange to our receipt: constant on synthetic input",
		"queue depth inside an engine: no metric; an engine that falls behind shows as merged book states",
	}}
	if pinned {
		r.SystemThreads = p.Environment.SystemThreads
	}
	return r
}

type stepResult struct {
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	UpdatesPerS int       `json:"updates_per_s_per_market"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	Passed      bool      `json:"passed"`
	// NotReady says why the step had no window; only Refused is measured then.
	NotReady string    `json:"not_ready,omitempty"`
	Findings []finding `json:"findings"`

	Input   inputResult            `json:"input"`
	Signals signalResult           `json:"signals"`
	Latency latencyResult          `json:"latency"`
	REST    restResult             `json:"rest"`
	Browser *renders               `json:"browser"`
	Hours   []hourSlice            `json:"hours"`
	Holes   map[string]holeResult  `json:"stream_holes"`
	Drops   dropResult             `json:"drops"`
	Backlog map[string]stageResult `json:"consumers"`
	Usage   map[string]usageResult `json:"usage"`
	Cores   float64                `json:"system_cores_used"` // sum of Usage
	// CPUFree is the idle share of the system's threads. It also covers what
	// is not in Usage: the kernel and docker's port forwarding.
	CPUFree float64       `json:"system_cpu_free"`
	Storage storageResult `json:"storage"`
	Client  ownResult     `json:"client"`
	// Refused is what the limits of the API refused since the clients of the
	// step started, by reason; null when the API did not say.
	Refused map[string]float64 `json:"refused_by_limits"`
}

type inputResult struct {
	Nominal  float64 `json:"nominal_per_s"`
	Achieved float64 `json:"achieved_per_s"`
	Rejected int64   `json:"rejected_records"`
	Merged   int64   `json:"merged_states"` // replaced by a newer one before the calculation
	Late     int64   `json:"late_states"`   // older than max_age_ms at the calculation
	// CoverageLoss is the share of time a market had no usable book.
	CoverageLoss float64 `json:"coverage_loss"`
	ExpectedLoss float64 `json:"expected_coverage_loss"`
}

type signalResult struct {
	// Eligible is what the engines published for the views of the streams,
	// once for every stream.
	Eligible int64 `json:"eligible"`
	// PublishedShare is Eligible against the number the input should give;
	// null in a burst. What is missing here, the engines did not calculate
	// in time.
	PublishedShare *float64 `json:"published_share"`
	Seen           events   `json:"seen"`
	// Slow is the slow client, which is in no other number of the streams.
	Slow            events `json:"slow_client"`
	SlowDisconnects int    `json:"slow_client_disconnects"`
}

type latencyResult struct {
	API         *histogram `json:"exchange_to_api"`
	APIShares   shares     `json:"api_within"`
	Engine      *histogram `json:"exchange_to_calculated"`
	Delivery    *histogram `json:"calculated_to_api"`
	RenderShare shares     `json:"render_within"`
}

// shares are the shares of the samples within the bounds of the rules.
type shares struct {
	Report float64 `json:"report_share_ms"`
	P95    float64 `json:"p95_ms"`
}

func sharesOf(h *histogram, r loadprofile.Rules) shares {
	return shares{Report: h.within(r.ReportShareMS), P95: h.within(r.P95MS)}
}

// hourSlice is the part of the window in one hour of the clock. The shares
// are of the expected samples, null when a burst makes them unknown.
type hourSlice struct {
	From        time.Time `json:"from"`
	Seconds     float64   `json:"seconds"`
	API         int64     `json:"api_samples"`
	APIShare    *float64  `json:"api_share"`
	APIWithin   shares    `json:"api_within"`
	REST        int64     `json:"rest_answers"`
	RESTShare   *float64  `json:"rest_share"`
	Render      int64     `json:"render_samples"`
	RenderShare *float64  `json:"render_share"`
}

type holeResult struct {
	Count   int     `json:"count"`
	Seconds float64 `json:"stream_seconds"`
}

type dropResult struct {
	Publisher      int64 `json:"publisher"`        // lifecycle events that an engine lost
	RecordedGaps   int64 `json:"recorded_gaps"`    // of those, recorded by history
	StreamGaps     int64 `json:"stream_gaps"`      // lost before history read them; recorded
	MissingOnBus   int64 `json:"missing_on_bus"`   // revisions beyond the publishers' losses
	MissingAtUsers int64 `json:"missing_at_users"` // revisions beyond those missing on the bus
	Unexplained    int64 `json:"unexplained"`
}

type stageResult struct {
	HandledPerS  float64 `json:"handled_per_s"`
	MaxWaiting   uint64  `json:"max_waiting"`
	MaxAgeS      float64 `json:"max_age_s"`
	AboveS       float64 `json:"longest_above_max_s"`
	WindowShare  float64 `json:"window_share"`
	LeftAtTheEnd uint64  `json:"waiting_at_the_end"`
}

type usageResult struct {
	Cores     float64 `json:"cores"`
	PeakCores float64 `json:"peak_cores"`
	MemoryMB  int64   `json:"max_memory_mb"`
}

// storageResult is the growth in the window.
type storageResult struct {
	DatabaseBytes int64 `json:"database_bytes"`
	WALBytes      int64 `json:"wal_bytes"`
	ArchiveBytes  int64 `json:"archive_bytes"`
	// StreamKeepsS is how long the signal stream keeps a message.
	StreamKeepsS float64 `json:"stream_keeps_s"`
	// DrainS is how long the consumers needed after the input stopped; null
	// when they did not finish.
	DrainS *float64 `json:"drain_s"`
}

type ownResult struct {
	Lag       *histogram `json:"lag"`
	Cores     float64    `json:"cores"`
	BusMissed int        `json:"bus_messages_missed"`
}

// window is everything observed while a step was measured.
type window struct {
	from, to      time.Time
	client        *client
	page          *browser // may be nil
	sampler       *sampler
	before, after counters
	views         map[topology.View]published
	coverageLoss  float64
	offline       []*stream // at the end of the window
	clientCPU     time.Duration
	busMissed     int
	drained       bool
	drainedIn     time.Duration
}

func (r *runner) collect(plan stepPlan, w window) stepResult {
	p, elapsed := r.profile, w.to.Sub(w.from)
	seconds := elapsed.Seconds()
	expected := p.Expect(plan.rate)
	nominal := expected.InputPerS * seconds
	if plan.kind == kindBurst {
		nominal = p.BurstInput(plan.rate, w.from, w.to)
	}
	published := w.after.Published - w.before.Published
	var excused []interval
	if plan.kind == kindBurst {
		excused = recovering(p, w.from, w.to)
	}
	w.client.rest.CurrentShare = currentShare(w.client.rest.polls, w.from, w.to, p.Clients.RestEvery, expected.SignalsPerView, excused)
	res := stepResult{
		Name: plan.name, Kind: plan.kind, UpdatesPerS: plan.rate, From: w.from.UTC(), To: w.to.UTC(),
		Input: inputResult{
			Nominal: nominal / seconds, Achieved: float64(published) / seconds, Rejected: w.after.Rejected - w.before.Rejected,
			Merged: w.after.Merged - w.before.Merged, Late: w.after.Late - w.before.Late,
			CoverageLoss: w.coverageLoss, ExpectedLoss: expected.CoverageLoss,
		},
		REST: w.client.rest, Holes: map[string]holeResult{}, Backlog: map[string]stageResult{}, Usage: map[string]usageResult{},
		Client: ownResult{Lag: w.client.lag, Cores: w.clientCPU.Seconds() / seconds, BusMissed: w.busMissed},
	}
	latency := newLatencies(p.Rules.ReportShareMS, p.Rules.P95MS)
	m := measured{
		InputShare: ptr(float64(published) / nominal), PlannedLogins: math.MaxInt64, CoverageExtra: w.coverageLoss - expected.CoverageLoss,
		HeartbeatHole: w.sampler.hole, Restarts: int64(w.sampler.restarts), CurrentShare: res.REST.CurrentShare,
		RESTErrors: res.REST.Errors, ClientLag: time.Duration(w.client.lag.quantile(0.99) * float64(time.Millisecond)),
		BusMissed: int64(w.busMissed),
	}
	res.Refused, m.Refused = refusedSince(w.before.Refused, w.after.Refused)

	// The streams.
	for _, s := range w.client.streams {
		if s.slow {
			res.Signals.Slow.add(s.follower.events)
			for _, h := range s.holes {
				if h.reason == holeTooSlow && h.from.After(w.from) && h.from.Before(w.to) {
					res.Signals.SlowDisconnects++
				}
			}
			continue
		}
		ev := s.follower.events
		res.Signals.Seen.add(ev)
		latency.merge(s.follower.latencies)
		onBus := w.views[s.view]
		res.Signals.Eligible += onBus.Upserts
		res.Drops.MissingAtUsers += max(0, ev.Skipped-onBus.Skipped)
		if ev.TimedCurrent == 0 || slices.Contains(w.offline, s) {
			m.SilentStreams++
		}
		logins := int64(0)
		for _, h := range s.holes {
			if lost := overlap(w.from, w.to, h.from, h.to); lost > 0 {
				sum := res.Holes[h.reason]
				res.Holes[h.reason] = holeResult{Count: sum.Count + 1, Seconds: sum.Seconds + lost.Seconds()}
				if h.reason == holeRelogin {
					logins++
				}
			}
		}
		m.PlannedLogins = min(m.PlannedLogins, logins)
	}
	res.Latency = latencyResult{
		API: latency.Total, APIShares: sharesOf(latency.Total, p.Rules), Engine: latency.Engine, Delivery: latency.Delivery,
	}
	if latency.Total.n > 0 {
		m.APIWithinP95 = ptr(res.Latency.APIShares.P95)
	}
	seen, slow := res.Signals.Seen, res.Signals.Slow
	m.Invalid = seen.Invalid + seen.CursorBreaks + slow.Invalid + slow.CursorBreaks
	m.ExpiredShown = seen.ExpiredShown + slow.ExpiredShown + res.REST.ExpiredShown
	if w.page != nil {
		res.Browser = w.page.renders
		res.Latency.RenderShare = sharesOf(res.Browser.Latency, p.Rules)
		m.ExpiredShown += res.Browser.Expired
		m.UnknownShown, m.TimedRenders = res.Browser.Unknown, res.Browser.Timed
		if res.Browser.Timed > 0 {
			m.RenderWithinP95 = ptr(res.Latency.RenderShare.P95)
		}
	}
	if measuring := len(w.client.streams) - p.Clients.Slow; plan.kind != kindBurst && measuring > 0 {
		res.Signals.PublishedShare = ptr(float64(res.Signals.Eligible) / (expected.UpsertsPerS * seconds * float64(measuring)))
	}
	m.Published = res.Signals.PublishedShare
	var whole hourSlice
	whole, res.Hours = r.slices(plan, w, latency)
	m.Samples = lowestShare(append([]hourSlice{whole}, res.Hours...), elapsed)

	// Losses.
	d := &res.Drops
	d.Publisher = w.after.PublisherLost - w.before.PublisherLost
	d.RecordedGaps = w.after.PublishGaps - w.before.PublishGaps
	d.StreamGaps = w.after.StreamGaps - w.before.StreamGaps
	for _, v := range w.views {
		d.MissingOnBus += v.Skipped
	}
	d.MissingOnBus = max(0, d.MissingOnBus-d.Publisher)
	d.Unexplained = max(0, d.Publisher-d.RecordedGaps) + d.MissingOnBus + d.MissingAtUsers
	m.Unexplained = d.Unexplained
	if published > 0 {
		m.Merged = ptr(float64(res.Input.Merged) / float64(published))
	}

	// The stages.
	keeps := streamWindow(w.before.Stream, w.after.Stream, elapsed)
	for _, name := range consumerNames {
		ages := w.sampler.ages[name]
		above := longestAbove(ages, p.Rules.BacklogAge.Max, excused)
		oldest := time.Duration(0)
		for _, a := range ages {
			oldest = max(oldest, a.age)
		}
		first, last := w.sampler.first[name], w.sampler.last[name]
		stage := stageResult{
			HandledPerS: float64(last.floor-first.floor) / seconds, MaxWaiting: w.sampler.pending[name], MaxAgeS: oldest.Seconds(),
			AboveS: above.Seconds(), WindowShare: oldest.Seconds() / keeps.Seconds(), LeftAtTheEnd: last.pending,
		}
		res.Backlog[name] = stage
		m.BacklogAbove = max(m.BacklogAbove, above)
		m.BacklogWindow = max(m.BacklogWindow, stage.WindowShare)
	}
	for name, u := range w.sampler.usage {
		res.Usage[name] = usageResult{Cores: u.cores(), PeakCores: u.peak, MemoryMB: u.memory >> 20}
		res.Cores += u.cores()
	}
	res.CPUFree = w.sampler.idle.cores() / float64(r.results.SystemThreads)
	m.CPUFree = res.CPUFree
	res.Storage = storageResult{
		DatabaseBytes: w.after.Database - w.before.Database, WALBytes: w.after.WAL - w.before.WAL,
		ArchiveBytes: w.after.Archive - w.before.Archive, StreamKeepsS: keeps.Seconds(),
	}
	if w.drained {
		res.Storage.DrainS = ptr(w.drainedIn.Seconds())
	}

	res.Findings = judge(plan.kind, p, m)
	res.Passed = passed(res.Findings)
	return res
}

// slices compares the samples with the expected ones, for the whole window
// and for its parts between the full hours of the clock.
func (r *runner) slices(plan stepPlan, w window, latency *latencies) (whole hourSlice, hours []hourSlice) {
	p, expected := r.profile, r.profile.Expect(plan.rate)
	share := func(n int64, of float64) *float64 {
		if plan.kind == kindBurst || of <= 0 {
			return nil
		}
		return ptr(float64(n) / of)
	}
	cut := func(from, to time.Time, api *histogram, rest int64, render *histogram) hourSlice {
		seconds := to.Sub(from).Seconds()
		streamSeconds := 0.0
		for _, s := range w.client.streams {
			if !s.slow {
				streamSeconds += seconds - loginTime(s.holes, from, to).Seconds()
			}
		}
		slice := hourSlice{
			From: from.UTC(), Seconds: seconds,
			API: api.n, APIShare: share(api.n, expected.UpsertsPerS*streamSeconds), APIWithin: sharesOf(api, p.Rules),
			REST: rest, RESTShare: share(rest, seconds/p.Clients.RestEvery.Seconds()),
		}
		if w.page != nil {
			if render != nil {
				slice.Render = render.n
			}
			slice.RenderShare = share(slice.Render, expected.RendersPerS*(seconds-loginTime(w.page.holes, from, to).Seconds()))
		}
		return slice
	}
	shown := &renders{}
	if w.page != nil {
		shown = w.page.renders
	}
	for h := w.from.Unix() / 3600; h <= w.to.Unix()/3600; h++ {
		from, to := time.Unix(h*3600, 0), time.Unix((h+1)*3600, 0)
		if from.Before(w.from) {
			from = w.from
		}
		if to.After(w.to) {
			to = w.to
		}
		hours = append(hours, cut(from, to, latency.hour(h), w.client.rest.Hours[h], shown.Hours[h]))
	}
	return cut(w.from, w.to, latency.Total, w.client.rest.Answers, shown.Latency), hours
}

// lowestShare is the lowest share of the expected samples in any slice that
// is long enough, or in the longest one of a short window.
func lowestShare(hours []hourSlice, elapsed time.Duration) *float64 {
	enough := min(minSlice, elapsed/2).Seconds()
	var lowest *float64
	for _, h := range hours {
		if h.Seconds < enough {
			continue
		}
		for _, share := range []*float64{h.APIShare, h.RESTShare, h.RenderShare} {
			if share != nil && (lowest == nil || *share < *lowest) {
				lowest = share
			}
		}
	}
	return lowest
}

// verdict is the error of a run that failed. The steps of a ramp above the
// ceiling fail by design.
func (r *results) verdict() error {
	if r.Mode == kindRamp {
		if r.Ceiling == nil {
			return errors.New("the ramp has no ceiling; see summary.txt")
		}
		return nil
	}
	for _, s := range r.Steps {
		if !s.Passed {
			return errors.New("the run did not pass its rules; see summary.txt")
		}
	}
	return nil
}

// write replaces result.json and summary.txt.
func (r *results) write() error {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	var text bytes.Buffer
	fmt.Fprintf(&text, "%s run, %s input, %d threads for the system, pinned: %v\n", r.Mode, r.Label, r.SystemThreads, r.Pinned)
	smaller := ""
	if r.Mode == kindFunctional {
		smaller = "; the smaller input of a functional run"
	}
	fmt.Fprintf(&text, "input: %d assets, %d markets, %.0f %% of the assets with an opportunity%s\n",
		r.Offered.Assets, r.Offered.Markets, 100*r.Offered.OpportunityShare, smaller)
	if c := r.Ceiling; c != nil {
		goal := "met"
		if !c.GoalMet {
			goal = "not met"
		}
		fmt.Fprintf(&text, "ceiling: %d updates/s in every market, held in all %d repeats, at least %.0f %% of the CPU free; goal %s\n",
			c.UpdatesPerS, c.Repeats, 100*c.CPUFree, goal)
	} else if r.Mode == kindRamp {
		fmt.Fprintln(&text, "ceiling: none, no step has held all its repeats")
	}
	for _, s := range r.Steps {
		s.print(&text)
	}
	return errors.Join(
		os.WriteFile(filepath.Join(r.dir, "result.json"), append(raw, '\n'), 0o644),
		os.WriteFile(filepath.Join(r.dir, "summary.txt"), text.Bytes(), 0o644))
}

func (s stepResult) print(w io.Writer) {
	verdict := "PASS"
	if !s.Passed {
		verdict = "FAIL"
	}
	fmt.Fprintf(w, "\n%s %s: %d updates/s in every market, %v\n", verdict, s.Name, s.UpdatesPerS, s.To.Sub(s.From).Round(time.Second))
	if s.NotReady != "" {
		fmt.Fprintf(w, "  %s\n", s.NotReady)
		return
	}
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(cells ...string) { fmt.Fprintln(t, "  "+strings.Join(cells, "\t")) }
	row("input", fmt.Sprintf("%.1f of %.1f updates/s", s.Input.Achieved, s.Input.Nominal))
	latency := func(name string, h *histogram, in *shares) {
		if h == nil || h.n == 0 {
			row(name, "no samples")
			return
		}
		cells := []string{name, fmt.Sprintf("p50 <= %.0f ms, p95 <= %.0f ms, max %.0f ms, %d samples", h.quantile(0.5), h.quantile(0.95), h.quantile(1), h.n)}
		if in != nil {
			cells[1] += fmt.Sprintf("; within the bounds %.2f %% and %.2f %%", 100*in.Report, 100*in.P95)
		}
		row(cells...)
	}
	seen := s.Signals.Seen
	latency("exchange to API", s.Latency.API, &s.Latency.APIShares)
	row("  eligible, not seen", fmt.Sprintf("%d of %d events, in no latency", max(0, s.Signals.Eligible-seen.Upserts), s.Signals.Eligible))
	latency("  to calculated", s.Latency.Engine, nil)
	latency("  calculated to API", s.Latency.Delivery, nil)
	if s.Browser != nil {
		latency("exchange to render", s.Browser.Latency, &s.Latency.RenderShare)
		behind := s.Browser.BusBehind
		row("  bus behind the page", fmt.Sprintf("%d revisions, at most %.1f ms", behind.n, behind.quantile(1)))
	}
	latency("REST age", s.REST.Age, nil)
	row("REST answers", fmt.Sprintf("%d, %d without a current signal, %d errors", s.REST.Answers, s.REST.Empty, s.REST.Errors))
	if share := s.REST.CurrentShare; share != nil {
		row("  current signals", fmt.Sprintf("%.1f %% of the expected ones", 100**share))
	}
	if share := s.Signals.PublishedShare; share != nil {
		row("engines", fmt.Sprintf("published %.1f %% of the expected signals", 100**share))
	}
	row("events", fmt.Sprintf("%d eligible, %d seen, %d of them expired on arrival, %d refreshes, %d skipped, %d invalid",
		s.Signals.Eligible, seen.Upserts, seen.LateExpired, seen.Refreshes, seen.Skipped, seen.Invalid))
	row("book states", fmt.Sprintf("%d merged with a newer one, %d too old at the calculation", s.Input.Merged, s.Input.Late))
	row("drops", fmt.Sprintf("%d events of the publisher, %d unexplained", s.Drops.Publisher, s.Drops.Unexplained))
	for _, name := range slices.Sorted(maps.Keys(s.Backlog)) {
		b := s.Backlog[name]
		row(name, fmt.Sprintf("%.1f events/s, oldest %.1f s, at most %d waiting", b.HandledPerS, b.MaxAgeS, b.MaxWaiting))
	}
	row("system CPU", fmt.Sprintf("%.2f cores, %.0f %% free", s.Cores, 100*s.CPUFree))
	for _, name := range slices.Sorted(maps.Keys(s.Usage)) {
		u := s.Usage[name]
		row("  "+name, fmt.Sprintf("%.2f cores, peak %.2f, %d MB", u.Cores, u.PeakCores, u.MemoryMB))
	}
	row("client", fmt.Sprintf("%.2f cores, 99 %% of its delays <= %.0f ms", s.Client.Cores, s.Client.Lag.quantile(0.99)))
	for _, f := range s.Findings {
		value := "not measured"
		if f.Value != nil {
			value = number(*f.Value)
		}
		row(f.Verdict, f.Rule, value, f.Limit)
	}
	_ = t.Flush() // the writer is a buffer or the terminal
}

func ptr(f float64) *float64 { return &f }

// number prints a value with at most four decimals.
func number(f float64) string {
	return strconv.FormatFloat(math.Round(f*1e4)/1e4, 'f', -1, 64)
}
