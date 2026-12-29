package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/topology"
)

const (
	// settle lets the start of the feeds and of the clients fade before the
	// window opens.
	settle = 15 * time.Second
	// readyWithin bounds the wait for all streams, markets and the page.
	readyWithin = 2 * time.Minute
)

// runner makes the steps of one run against one stand.
type runner struct {
	profile  loadprofile.Profile
	stand    *stand
	accounts []*account // the last one is the browser's
	views    []topology.View
	shown    topology.View // the one a page shows to an account that never chose another
	results  *results
}

// runLoad starts the system, makes the steps of a mode and writes the
// results to dir after every step. A failed rule is an error.
func runLoad(ctx context.Context, p loadprofile.Profile, mode string, rate int, dir string) (err error) {
	if mode == kindOverload && rate == 0 {
		return errors.New("an overload run needs -rate, the measured ceiling")
	}
	if rate == 0 {
		rate = p.Ramp.Floor
	}
	if mode == kindFunctional {
		p = p.ForFunctional()
	}
	set, err := loadSettings()
	if err != nil {
		return err
	}
	s, err := startStand(ctx, set, p, dir)
	if err != nil {
		return err
	}
	defer s.stop()
	r := &runner{profile: p, stand: s, results: newResults(dir, p, mode, set.pinned)}
	topo, err := topology.Load(filepath.Join(dir, "config", "topology.json"))
	if err != nil {
		return err
	}
	r.views, r.shown = viewsOf(topo), topo.Default
	members := (p.Clients.WebSocket+p.Clients.PerAccount-1)/p.Clients.PerAccount + p.Clients.Browser
	if r.accounts, err = s.register(ctx, members, r.views); err != nil {
		return fmt.Errorf("prepare the accounts: %w", err)
	}

	switch mode {
	case kindFunctional:
		_, err = r.step(ctx, stepPlan{name: mode, kind: mode, rate: rate, length: p.Functional.Duration, relogin: p.Functional.ReloginEvery})
	case kindRamp:
		err = r.ramp(ctx)
	case kindOverload:
		over := int(math.Ceil(float64(rate) * p.Overload.Factor))
		_, err = r.step(ctx, stepPlan{name: mode, kind: mode, rate: over, length: p.Overload.Duration, relogin: p.Clients.ReloginEvery})
	case kindBurst:
		_, err = r.step(ctx, stepPlan{name: mode, kind: mode, rate: rate, length: p.Burst.Total, relogin: p.Clients.ReloginEvery})
	}
	if err != nil {
		return err
	}
	return r.results.verdict()
}

func (r *runner) ramp(ctx context.Context) (err error) {
	r.results.Ceiling, err = climb(r.profile.Ramp, func(name string, rate int) (stepResult, error) {
		return r.step(ctx, stepPlan{name: name, kind: kindRamp, rate: rate, length: r.profile.Ramp.Step, relogin: r.profile.Clients.ReloginEvery})
	})
	return errors.Join(err, r.results.write())
}

// errNotReady is a step whose clients or markets did not start in time.
var errNotReady = errors.New("not ready")

// climb raises the rate until a step fails. The ceiling is the highest step
// that passed and then also holds all its repeats; without one there is an
// error. When the lowest step fails, one more is made, because its numbers
// show the limit of each stage. A step that is not ready has failed, except
// the lowest, where the stand itself must be broken.
func climb(p loadprofile.Ramp, step func(name string, rate int) (stepResult, error)) (*ceilingResult, error) {
	try := func(name string, rate int) (stepResult, error) {
		res, err := step(name, rate)
		if errors.Is(err, errNotReady) {
			err = nil // res has not passed
		}
		return res, err
	}
	var passed []stepResult
	for i, rate := range p.UpdatesPerS {
		name := fmt.Sprintf("ramp-%d", rate)
		if i == 0 {
			res, err := step(name, rate)
			if err != nil {
				return nil, err
			}
			if res.Passed {
				passed = append(passed, res)
				continue
			}
			err = fmt.Errorf("the ramp failed at its lowest step, %d updates/s: there is no ceiling", rate)
			if len(p.UpdatesPerS) > 1 {
				next := p.UpdatesPerS[1]
				_, nextErr := try(fmt.Sprintf("ramp-%d", next), next)
				err = errors.Join(err, nextErr)
			}
			return nil, err
		}
		res, err := try(name, rate)
		if err != nil {
			return nil, fmt.Errorf("%w; the highest step that passed, %d updates/s, was not repeated", err, passed[len(passed)-1].UpdatesPerS)
		}
		if !res.Passed {
			break
		}
		passed = append(passed, res)
	}
	for ; len(passed) > 0; passed = passed[:len(passed)-1] {
		top := passed[len(passed)-1]
		free, held := top.CPUFree, true
		for i := 0; held && i < p.RepeatLast; i++ {
			res, err := try(fmt.Sprintf("ramp-%d-repeat-%d", top.UpdatesPerS, i+1), top.UpdatesPerS)
			if err != nil {
				return nil, err
			}
			free, held = min(free, res.CPUFree), res.Passed
		}
		if held {
			return &ceilingResult{
				UpdatesPerS: top.UpdatesPerS, Repeats: p.RepeatLast, CPUFree: free,
				GoalMet: top.UpdatesPerS >= p.Goal && free >= p.CPUFree,
			}, nil
		}
	}
	return nil, errors.New("no step held all its repeats: there is no ceiling")
}

type stepPlan struct {
	name, kind string
	rate       int // updates per second of every market
	length     time.Duration
	relogin    time.Duration
}

// step runs the feeds at one rate against the running services and judges
// the window.
func (r *runner) step(ctx context.Context, plan stepPlan) (res stepResult, err error) {
	log.Printf("step %s: %d updates/s in every market for %v", plan.name, plan.rate, plan.length)
	p, s := r.profile, r.stand
	run := loadprofile.RunSteady
	if plan.kind == kindBurst {
		run = loadprofile.RunBurst
	}
	files, err := p.Render(run, plan.rate)
	if err != nil {
		return res, err
	}
	config := filepath.Join(s.evidence, "config", plan.name)
	if err := files.Write(config); err != nil {
		return res, err
	}

	members := len(r.accounts) - p.Clients.Browser
	c := newClient(s.webURL, p, r.accounts[:members], r.views, plan.relogin)
	stepCtx, stopClients := context.WithCancel(ctx)
	defer stopClients()
	var clients sync.WaitGroup
	// Also after an error: the clients must end before the services.
	defer clients.Wait()
	defer stopClients()

	watched := newBus(r.shown)
	var page *browser
	if p.Clients.Browser > 0 {
		page = &browser{
			client: c, account: r.accounts[members], path: s.chromium,
			renders: newRenders(watched, p.Rules.ReportShareMS, p.Rules.P95MS),
		}
	}
	if err := watched.subscribe(s.nc); err != nil {
		return res, err
	}
	defer watched.close()
	if plan.kind == kindBurst {
		waitCalm(ctx, p, 3*settle) // its backlog would last into the window
	}
	defer s.stopFeeds()
	if err := s.startFeeds(ctx, plan.name, config); err != nil {
		return res, err
	}
	// Clients that a limit refuses try again until they succeed, so nothing
	// else shows it: count from before the first login.
	var before, after counters
	if err := s.readRefused(ctx, &before); err != nil {
		return res, err
	}
	clients.Go(func() { c.run(stepCtx) })
	if page != nil {
		clients.Go(func() { page.run(stepCtx) })
	}
	markets := p.Input.Assets * len(p.Input.Venues)
	started := time.Now()
	if err := waitReady(ctx, c, page, watched, markets); err != nil {
		if !errors.Is(err, errNotReady) || s.alive() != nil {
			return res, errors.Join(err, s.alive())
		}
		stopClients()
		clients.Wait()
		s.stopFeeds()
		res = stepResult{
			Name: plan.name, Kind: plan.kind, UpdatesPerS: plan.rate, From: started.UTC(), To: time.Now().UTC(), NotReady: err.Error(),
		}
		if err := s.readRefused(ctx, &after); err != nil {
			log.Print(err) // the report of the step matters more
		}
		res.Refused, _ = refusedSince(before.Refused, after.Refused)
		if err := r.finish(res); err != nil {
			return res, err
		}
		if plan.kind == kindRamp {
			if err := s.waitDrained(ctx, drainBetweenSteps); err != nil {
				return res, err
			}
			// The next step would count what the engines have yet to log.
			if err := s.waitEngines(ctx); err != nil {
				return res, err
			}
		}
		return res, err
	}
	pause(ctx, settle)
	if plan.kind == kindBurst {
		waitCalm(ctx, p, time.Second)
	}

	// The window.
	if err := errors.Join(s.readStorage(ctx, &before), s.readFeeds(ctx, &before)); err != nil {
		return res, err
	}
	if _, err := s.readEngines(&before); err != nil {
		return res, err
	}
	timeline, err := os.Create(filepath.Join(s.evidence, plan.name+"-timeline.csv"))
	if err != nil {
		return res, err
	}
	defer timeline.Close()
	m, err := newSampler(ctx, s, r.results.SystemThreads, timeline)
	if err != nil {
		return res, err
	}
	from, cpu := time.Now(), ownCPU()
	watched.begin(from)
	if page != nil {
		page.renders.begin(from)
	}
	c.measuring.Store(true)
	windowCtx, closeWindow := context.WithTimeout(ctx, plan.length)
	runErr := m.run(windowCtx)
	closeWindow()
	c.measuring.Store(false)
	to := time.Now()
	if page != nil {
		page.renders.end(to)
	}
	cpu = ownCPU() - cpu
	views, loss := watched.end(from, to, markets)
	offline := c.offline()
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if runErr != nil {
		return res, runErr
	}
	if err := errors.Join(s.readFeeds(ctx, &after), s.readStorage(ctx, &after), s.readRefused(ctx, &after)); err != nil {
		return res, err
	}
	pause(ctx, probeLag)
	stopClients()
	clients.Wait()
	if page != nil {
		page.renders.finish()
	}
	s.stopFeeds()

	// What the services still do and log after the window.
	drained := time.Now()
	limit := drainWithin
	if plan.kind == kindRamp {
		limit = drainBetweenSteps
	}
	drainErr := s.waitDrained(ctx, limit)
	drainedIn := time.Since(drained)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if drainErr != nil {
		log.Print(drainErr)
	}
	if err := s.waitEngines(ctx); err != nil {
		return res, err
	}
	if _, err := s.readEngines(&after); err != nil {
		return res, err
	}
	// The losses counted above can have their gaps recorded only by now.
	var late counters
	if err := s.readStorage(ctx, &late); err != nil {
		return res, err
	}
	after.PublishGaps, after.StreamGaps = late.PublishGaps, late.StreamGaps
	busMissed, err := watched.missed()
	if err != nil {
		return res, err
	}

	res = r.collect(plan, window{
		from: from, to: to, client: c, page: page, sampler: m, before: before, after: after,
		views: views, coverageLoss: loss, offline: offline, clientCPU: cpu, busMissed: busMissed,
		drained: drainErr == nil, drainedIn: drainedIn,
	})
	if err := r.finish(res); err != nil {
		return res, err
	}
	if drainErr != nil && plan.kind == kindRamp {
		// The next step would start with this one's backlog.
		return res, drainErr
	}
	return res, nil
}

// finish adds a step to the results.
func (r *runner) finish(res stepResult) error {
	r.results.Steps = append(r.results.Steps, res)
	if err := r.results.write(); err != nil {
		return err
	}
	res.print(os.Stdout)
	return nil
}

// waitReady waits until every stream has a state, every market a usable
// book and the page follows its stream.
func waitReady(ctx context.Context, c *client, page *browser, b *bus, markets int) error {
	for deadline := time.Now().Add(readyWithin); ; pause(ctx, 500*time.Millisecond) {
		streams, usable, open := c.live(), b.usable(), page == nil || page.live.Load()
		if streams == len(c.streams) && usable == markets && open {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w within %v: %d of %d streams, %d of %d markets, browser %v",
				errNotReady, readyWithin, streams, len(c.streams), usable, markets, open)
		}
	}
}

// waitCalm waits for the end of a burst and its recovery, so that each burst
// of the window lies in it as a whole. A burst that starts within lead is
// waited for as well.
func waitCalm(ctx context.Context, p loadprofile.Profile, lead time.Duration) {
	now := time.Now()
	for _, i := range recovering(p, now, now.Add(lead)) {
		if now.Before(i.to) {
			log.Printf("waiting %v for the end of a burst", i.to.Sub(now).Round(time.Second))
			pause(ctx, i.to.Sub(now))
		}
	}
}

func viewsOf(t topology.Config) []topology.View {
	var out []topology.View
	for _, preset := range t.Presets {
		for _, size := range preset.Sizes {
			out = append(out, topology.View{PresetVersion: preset.Version, RequestedQuote: size})
		}
	}
	return out
}
