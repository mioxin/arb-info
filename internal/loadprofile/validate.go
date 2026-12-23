package loadprofile

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/mioxin/arb-info/internal/pricing"
)

const (
	// Product limits the clients must respect (internal/access defaults).
	maxStreamsPerAccount = 5
	sessionTTL           = 12 * time.Hour
	// gapRecovery is how long a synthetic feed leaves a gap open.
	gapRecovery = time.Second
	// maxRate is far above any documented venue rate.
	maxRate = 1000
)

// reserveMargin is how far the sell reserve must exceed the largest size at
// the lowest mid. Pricing excludes a result that needs more base than the
// reserve, so a tight one would silently close the largest size.
var reserveMargin = big.NewRat(3, 2)

// problems collects every violation, so one run shows them all.
type problems []error

func (p *problems) require(ok bool, format string, args ...any) {
	if !ok {
		*p = append(*p, fmt.Errorf(format, args...))
	}
}

// atLeast requires a duration of min or more.
func (p *problems) atLeast(name string, d, min time.Duration) {
	p.require(d >= min, "%s is %v, want at least %v", name, d, min)
}

// share requires a fraction above 0 and up to 1.
func (p *problems) share(name string, v float64) {
	p.require(v > 0 && v <= 1, "%s is %v, want a fraction above 0 and up to 1", name, v)
}

func (p Profile) validate(approvedVenues []string) error {
	var bad problems
	bad.require(p.Version == 1, "version %d is not supported", p.Version)
	bad.require(p.Label == "synthetic" || p.Label == "live", "label %q must be synthetic or live", p.Label)
	bad.require(p.Label != "live" || len(approvedVenues) >= 2,
		"label live needs two approved_live_venues, catalog.yaml has %d", len(approvedVenues))
	bad.require(p.Engines >= 1 && p.Engines <= p.Input.Assets, "engines is %d, want 1 to the number of assets", p.Engines)
	p.validateSetting(&bad)
	p.validateInput(&bad)
	p.validateClients(&bad)
	p.validateRuns(&bad)
	p.validateRules(&bad)
	return errors.Join(bad...)
}

func (p Profile) validateSetting(bad *problems) {
	e := p.Environment
	bad.require(e.Site != "" && e.ClientLocation != "", "environment needs site and client_location")
	bad.require(e.Region == nil || *e.Region != "", "environment.region must be null or named")
	bad.require(e.SystemThreads > 0 && e.ClientThreads > 0, "environment needs system_threads and client_threads")
	bad.require(p.Clocks.Source == p.Label, "clocks.source %q must equal the label %q", p.Clocks.Source, p.Label)
	bad.require(p.Clocks.RequireSynchronized, "clocks.require_synchronized must be true: bursts and turns follow the wall clock")
	bad.require(p.Clocks.MaxOffsetMS > 0, "clocks.max_offset_ms must be positive")
}

func (p Profile) validateInput(bad *problems) {
	in := p.Input
	for _, v := range in.Venues {
		_, ok := venueFormats[v]
		bad.require(ok, "input.venues: no synthetic feed for %q", v)
	}
	bad.require(len(in.Venues) >= 2 && !repeats(in.Venues), "input.venues needs at least two different venues")
	available := len(p.candidates())
	bad.require(in.Assets >= 1 && in.Assets <= available,
		"input.assets is %d, %s has %d on all venues", in.Assets, in.Fees, available)
	bad.require(in.DepthLevels > 0 && in.QuantityScale > 0, "input needs depth_levels and quantity_scale")
	bad.require(in.BandTicks > 0 && in.Opportunity.GapTicks > 0, "input needs band_ticks and opportunity.gap_ticks")
	bad.share("input.opportunity.share", in.Opportunity.Share)
	p.wholeAssets(bad, "input.opportunity.share", in.Opportunity.Share)
	bad.atLeast("input.opportunity.rotate_every", in.Opportunity.RotateEvery, time.Second)
	bad.atLeast("input.faults.sync_for", in.Faults.SyncFor, time.Second)
	bad.require(in.Faults.ReconnectEvery > in.Faults.SyncFor, "input.faults.reconnect_every must exceed sync_for")
	bad.require(in.Faults.GapRecoveryMax > gapRecovery, "input.faults.gap_recovery_max must exceed %v, the length of a gap", gapRecovery)
	bad.require(in.Faults.GapEvery > in.Faults.GapRecoveryMax, "input.faults.gap_every must exceed gap_recovery_max")
	if in.Faults.DuplicateEvery != 0 {
		bad.atLeast("input.faults.duplicate_every (0s switches it off)", in.Faults.DuplicateEvery, 2*time.Second)
	}
	bad.require(in.MaxAgeMS > 0 && in.MaxLegDiffMS > 0 && in.MaxLegDiffMS <= in.MaxAgeMS,
		"input needs max_age_ms and a max_leg_difference_ms within it")
	bad.require(p.Presets.Count > 0, "presets.count must be positive")
	if err := p.checkReserve(); err != nil {
		*bad = append(*bad, err)
	}
}

// checkReserve compares the sell reserve with what the largest size sells
// at the lowest mid.
func (p Profile) checkReserve() error {
	mid, tick, err := p.midAndTick()
	if err != nil {
		return err
	}
	lowest := mid - p.Input.BandTicks*tick
	if lowest <= int64(p.Input.DepthLevels)*tick {
		return errors.New("input.band_ticks and depth_levels reach a price of zero")
	}
	reserve, err := decimal(p.Input.SellReserve)
	if err != nil {
		return fmt.Errorf("input.prefunded_sell_base: %w", err)
	}
	if len(p.Presets.Sizes) == 0 {
		return errors.New("presets.sizes is empty")
	}
	for _, size := range p.Presets.Sizes {
		quote, err := decimal(size)
		if err != nil {
			return fmt.Errorf("presets.sizes: %w", err)
		}
		need := quote.Quo(quote, big.NewRat(lowest, 100))
		if need.Mul(need, reserveMargin); reserve.Cmp(need) < 0 {
			return fmt.Errorf("input.prefunded_sell_base %s is too small: size %s needs %s with the margin",
				p.Input.SellReserve, size, need.FloatString(2))
		}
	}
	return nil
}

func (p Profile) validateClients(bad *problems) {
	c := p.Clients
	bad.require(c.WebSocket > 0, "clients.websocket must be positive")
	bad.require(c.PerAccount >= 1 && c.PerAccount <= maxStreamsPerAccount,
		"clients.per_account is %d, an account may open 1 to %d streams", c.PerAccount, maxStreamsPerAccount)
	bad.require(c.Browser >= 0, "clients.browser must not be negative")
	bad.require(c.Slow >= 0 && c.Slow <= c.WebSocket, "clients.slow must be a part of clients.websocket")
	bad.atLeast("clients.rest_every", c.RestEvery, time.Second)
	bad.require(c.Filters == "none", "clients.filters %q is not supported, want none", c.Filters)
	bad.atLeast("clients.relogin_every", c.ReloginEvery, time.Minute)
	bad.require(c.ReloginEvery < sessionTTL, "clients.relogin_every must be shorter than a session, %v", sessionTTL)
}

func (p Profile) validateRuns(bad *problems) {
	f := p.Functional
	bad.atLeast("functional.relogin_every", f.ReloginEvery, time.Second)
	bad.require(f.Duration > f.ReloginEvery, "functional.duration must exceed relogin_every")
	bad.require(f.Assets >= p.Engines && f.Assets <= p.Input.Assets,
		"functional.assets is %d, want the number of engines, %d, to input.assets, %d", f.Assets, p.Engines, p.Input.Assets)
	bad.share("functional.opportunity_share", f.OpportunityShare)
	p.ForFunctional().wholeAssets(bad, "functional.opportunity_share", f.OpportunityShare)

	r := p.Ramp
	ascending := len(r.UpdatesPerS) > 0 && slices.IsSorted(r.UpdatesPerS) && !repeats(r.UpdatesPerS)
	bad.require(ascending && validRate(r.UpdatesPerS[0]) && validRate(r.UpdatesPerS[len(r.UpdatesPerS)-1]),
		"ramp.updates_per_s must rise within 1 to %d", maxRate)
	bad.atLeast("ramp.step", r.Step, time.Second)
	bad.require(r.RepeatLast > 0, "ramp.repeat_last must be positive")
	bad.require(slices.Contains(r.UpdatesPerS, r.Floor), "ramp.floor %d is not a step", r.Floor)
	bad.require(slices.Contains(r.UpdatesPerS, r.Goal) && r.Goal >= r.Floor, "ramp.goal %d is not a step from the floor on", r.Goal)
	bad.require(r.CPUFree >= 0 && r.CPUFree < 1, "ramp.cpu_free must be a fraction below 1")

	bad.require(p.Overload.Factor > 1, "overload.factor must exceed 1")
	bad.atLeast("overload.duration", p.Overload.Duration, time.Second)

	b := p.Burst
	bad.require(len(b.UpdatesPerS) == len(p.Input.Venues), "burst.updates_per_s must name exactly the input venues")
	for _, v := range p.Input.Venues {
		bad.require(validRate(b.UpdatesPerS[v]), "burst.updates_per_s.%s must be 1 to %d", v, maxRate)
	}
	bad.share("burst.share", b.Share)
	p.wholeAssets(bad, "burst.share", b.Share)
	bad.require(b.Share >= p.Input.Opportunity.Share, "burst.share must not be below input.opportunity.share")
	bad.atLeast("burst.duration", b.Duration, time.Second)
	bad.require(b.Every > b.Duration, "burst.every must exceed burst.duration")
	bad.require(b.Total >= b.Every, "burst.total must hold at least one burst")

	s := p.Soak
	bad.require(s.UpdatesPerS == nil || validRate(*s.UpdatesPerS), "soak.updates_per_s must be null or 1 to %d", maxRate)
	bad.atLeast("soak.warmup", s.Warmup, time.Second)
	bad.atLeast("soak.window", s.Window, time.Second)
	bad.require(s.Total >= s.Warmup+s.Window, "soak.total %v is below warmup plus window, %v", s.Total, s.Warmup+s.Window)
}

func (p Profile) validateRules(bad *problems) {
	r := p.Rules
	bad.require(r.P95MS > 0, "rules.p95_ms must be positive")
	bad.require(r.ReportShareMS > 0 && r.ReportShareMS <= r.P95MS, "rules.report_share_ms must be positive and within p95_ms")
	bad.share("rules.input_rate_min", r.InputRateMin)
	bad.share("rules.samples_min", r.SamplesMin)
	bad.share("rules.current_share_min", r.CurrentShareMin)
	bad.share("rules.backlog_age.window_share_max", r.BacklogAge.WindowShareMax)
	for _, limit := range []struct {
		name  string
		value float64
	}{{"merged_max", r.MergedMax}, {"coverage_loss_extra", r.CoverageLossExtra}, {"memory_growth_max", r.MemoryGrowthMax}} {
		bad.require(limit.value >= 0 && limit.value < 1, "rules.%s must be a fraction below 1", limit.name)
	}
	bad.require(r.PruningSeen, "rules.pruning_seen must be true: a soak outlasts the archive's 24 h")
	bad.require(r.UnexplainedDrops >= 0 && r.Restarts >= 0, "rules.unexplained_drops and rules.restarts must not be negative")
	bad.atLeast("rules.backlog_age.max", r.BacklogAge.Max, time.Millisecond)
	bad.require(r.BacklogAge.Tolerated >= r.BacklogAge.Max, "rules.backlog_age.tolerated must not be below max")
	bad.atLeast("rules.burst_recovery", r.BurstRecovery, time.Second)
	bad.atLeast("rules.heartbeat_hole_max", r.HeartbeatHoleMax, time.Second)

	c := p.Recovery
	bad.atLeast("recovery.rpo", c.RPO, time.Second)
	bad.atLeast("recovery.rto", c.RTO, time.Second)
	bad.atLeast("recovery.rto_scripted", c.RTOScripted, time.Second)
	bad.atLeast("recovery.archive_timeout", c.ArchiveTimeout, time.Second)
	bad.require(c.RTOScripted <= c.RTO, "recovery.rto_scripted must be within rto")
	bad.require(c.ArchiveTimeout < c.RPO, "recovery.archive_timeout must be shorter than rpo")
}

// wholeAssets requires the share to select a whole number of assets, so
// that exactly this share can be open.
func (p Profile) wholeAssets(bad *problems, name string, share float64) {
	n := share * float64(p.Input.Assets)
	bad.require(math.Abs(n-math.Round(n)) < 1e-9, "%s of %d assets is not a whole number", name, p.Input.Assets)
}

func (p Profile) openAssets(share float64) int {
	return int(math.Round(share * float64(p.Input.Assets)))
}

func validRate(perSecond int) bool { return perSecond >= 1 && perSecond <= maxRate }

func repeats[T comparable](values []T) bool {
	for i, v := range values {
		if slices.Contains(values[:i], v) {
			return true
		}
	}
	return false
}

// decimal parses a positive decimal in the product's wire form.
func decimal(s string) (*big.Rat, error) {
	if _, err := pricing.CanonicalPositive(s); err != nil {
		return nil, err
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("%q is not a decimal", s)
	}
	return r, nil
}
