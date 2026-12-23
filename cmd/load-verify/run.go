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

// ramp climbs until a step fails and then repeats the last passing one.
func (r *runner) ramp(ctx context.Context) error {
	ceiling := 0
	plan := func(name string, rate int) stepPlan {
		return stepPlan{name: name, kind: kindRamp, rate: rate, length: r.profile.Ramp.Step, relogin: r.profile.Clients.ReloginEvery}
	}
	for _, rate := range r.profile.Ramp.UpdatesPerS {
		ok, err := r.step(ctx, plan(fmt.Sprintf("ramp-%d", rate), rate))
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		ceiling = rate
	}
	if ceiling == 0 {
		return errors.New("the ramp failed at its floor: there is no rate to repeat")
	}
	repeated := 0
	for i := range r.profile.Ramp.RepeatLast {
		ok, err := r.step(ctx, plan(fmt.Sprintf("ramp-%d-repeat-%d", ceiling, i+1), ceiling))
		if err != nil {
			return err
		}
		if ok {
			repeated++
		}
	}
	r.results.Ceiling = &ceilingResult{UpdatesPerS: ceiling, Repeated: repeated, Repeats: r.profile.Ramp.RepeatLast}
	return r.results.write()
}

type stepPlan struct {
	name, kind string
	rate       int // updates per second of every market
	length     time.Duration
	relogin    time.Duration
}

// step runs the feeds at one rate against the running services and judges
// the window.
func (r *runner) step(ctx context.Context, plan stepPlan) (ok bool, err error) {
	log.Printf("step %s: %d updates/s in every market for %v", plan.name, plan.rate, plan.length)
	p, s := r.profile, r.stand
	run := loadprofile.RunSteady
	if plan.kind == kindBurst {
		run = loadprofile.RunBurst
	}
	files, err := p.Render(run, plan.rate)
	if err != nil {
		return false, err
	}
	config := filepath.Join(s.evidence, "config", plan.name)
	if err := files.Write(config); err != nil {
		return false, err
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
			renders: newRenders(watched.start, p.Rules.ReportShareMS, p.Rules.P95MS),
		}
	}
	if err := watched.subscribe(s.nc); err != nil {
		return false, err
	}
	defer watched.close()
	if plan.kind == kindBurst {
		waitCalm(ctx, p, 3*settle) // its backlog would last into the window
	}
	defer s.stopFeeds()
	if err := s.startFeeds(ctx, plan.name, config); err != nil {
		return false, err
	}
	clients.Go(func() { c.run(stepCtx) })
	if page != nil {
		clients.Go(func() { page.run(stepCtx) })
	}
	markets := p.Input.Assets * len(p.Input.Venues)
	if err := waitReady(ctx, c, page, watched, markets); err != nil {
		return false, err
	}
	pause(ctx, settle)
	if plan.kind == kindBurst {
		waitCalm(ctx, p, time.Second)
	}

	// The window.
	var before, after counters
	if err := errors.Join(s.readStorage(ctx, &before), s.readFeeds(ctx, &before)); err != nil {
		return false, err
	}
	if _, err := s.readEngines(&before); err != nil {
		return false, err
	}
	timeline, err := os.Create(filepath.Join(s.evidence, plan.name+"-timeline.csv"))
	if err != nil {
		return false, err
	}
	defer timeline.Close()
	m, err := newSampler(ctx, s, r.results.SystemThreads, timeline)
	if err != nil {
		return false, err
	}
	from, cpu := time.Now(), ownCPU()
	watched.begin(from)
	c.measuring.Store(true)
	windowCtx, closeWindow := context.WithTimeout(ctx, plan.length)
	runErr := m.run(windowCtx)
	closeWindow()
	c.measuring.Store(false)
	to := time.Now()
	cpu = ownCPU() - cpu
	views, loss := watched.end(from, to, markets)
	offline := c.offline()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if runErr != nil {
		return false, runErr
	}
	if err := errors.Join(s.readFeeds(ctx, &after), s.readStorage(ctx, &after)); err != nil {
		return false, err
	}
	stopClients()
	clients.Wait()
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
		return false, ctx.Err()
	}
	if drainErr != nil {
		log.Print(drainErr)
	}
	if err := s.waitEngines(ctx); err != nil {
		return false, err
	}
	if _, err := s.readEngines(&after); err != nil {
		return false, err
	}
	busDropped, err := watched.dropped()
	if err != nil {
		return false, err
	}

	res := r.collect(plan, window{
		from: from, to: to, client: c, page: page, sampler: m, before: before, after: after,
		views: views, coverageLoss: loss, offline: offline, clientCPU: cpu, busDropped: busDropped,
		drained: drainErr == nil, drainedIn: drainedIn,
	})
	r.results.Steps = append(r.results.Steps, res)
	if err := r.results.write(); err != nil {
		return false, err
	}
	res.print(os.Stdout)
	if drainErr != nil && plan.kind == kindRamp {
		// The next step would start with this one's backlog.
		return false, drainErr
	}
	return res.Passed, nil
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
			return fmt.Errorf("not ready within %v: %d of %d streams, %d of %d markets, browser %v",
				readyWithin, streams, len(c.streams), usable, markets, open)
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
