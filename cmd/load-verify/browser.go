package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

const (
	probeScript = "qa/load/probe.mjs"
	// clockTick is how late the page may remove an expired row: its clock
	// moves every 250 ms, and the removal needs a frame.
	clockTick = 500 * time.Millisecond
	// firstRows is how soon after it goes live a page has shown the rows of
	// its first snapshot, which can be older than the bus remembers.
	firstRows = time.Second
	// probeLag covers the way of the last frame of the window to renders:
	// the probe reports four times a second.
	probeLag = 2 * time.Second
	// lookAgain is when a revision that the bus did not know is looked up a
	// second time: the page and this program receive it on separate ways.
	lookAgain = time.Second
	// maxLookups bounds the second lookups that are kept one by one, those
	// that found the revision and the others each.
	maxLookups = 100
)

// renders is what the browser showed in the window. Its events count by the
// time of their frame.
type renders struct {
	Shown     int64                `json:"shown_revisions"`
	Timed     int64                `json:"timed"`
	Refreshes int64                `json:"refreshes"`
	Snapshots int64                `json:"from_snapshot"` // rows of a page that just opened; not timed
	Unknown   int64                `json:"unknown"`       // revisions that neither lookup found on the bus
	FoundLate int64                `json:"found_late"`    // by the second lookup; counted above as well
	Lookups   []lookup             `json:"second_lookups"`
	Expired   int64                `json:"expired_shown"`
	Latency   *histogram           `json:"exchange_to_render"`
	Hours     map[int64]*histogram `json:"-"`
	exact     []int64

	bus *bus

	mu       sync.Mutex
	from, to time.Time       // the window; zero while unknown
	rows     map[string]*row // the rows on the page
	begun    time.Time       // when the page went live
	pending  []*row          // wait for the second lookup, oldest first
}

// row is a revision on the page.
type row struct {
	revision
	start start // zero while the bus does not know the revision
	shown time.Time
	begun time.Time // when its page went live
	left  time.Time // zero while it is on the page
	look  lookup    // of a pending row
}

// lookup tells about a revision that the bus did not know when the page
// reported it.
type lookup struct {
	Episode  string    `json:"episode"`
	Revision int64     `json:"revision"`
	Shown    time.Time `json:"shown_at"`    // its frame
	Reported time.Time `json:"reported_at"` // when the line of the probe arrived
	SinceS   float64   `json:"page_live_s"` // age of the page at the frame
	// The newest revision of the episode the bus knew then; 0 for none.
	Newest        int64     `json:"newest_revision"`
	NewestExpires time.Time `json:"newest_expires_at,omitzero"`
	// Of the revision, when the second lookup found it.
	Found      bool      `json:"found"`
	Calculated time.Time `json:"calculated_at,omitzero"`
	OnBus      time.Time `json:"on_bus_at,omitzero"`
}

func newRenders(b *bus, exact ...int64) *renders {
	return &renders{
		Latency: newHistogram(exact...), Hours: map[int64]*histogram{}, exact: exact,
		bus: b, rows: map[string]*row{}, Lookups: []lookup{},
	}
}

// probeEvent is a line of the probe.
type probeEvent struct {
	Event    string `json:"event"`
	Episode  string `json:"episode"`
	Revision int64  `json:"revision"`
	AtMS     int64  `json:"at_ms"`
}

// opened forgets the rows of the page before. Its pending ones still get
// their second lookup.
func (r *renders) opened(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settle(now)
	r.rows, r.begun = map[string]*row{}, time.Time{}
}

func (r *renders) begin(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.from = at
}

func (r *renders) end(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.to = at
}

// finish checks the rows that the page still shows after the window. No
// event may follow.
func (r *renders) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.pending {
		r.second(w)
	}
	r.pending = nil
	for episode := range r.rows {
		r.leave(episode, r.to)
	}
}

// event takes a line of the probe, which arrived now.
func (r *renders) event(e probeEvent, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settle(now)
	at := time.UnixMilli(e.AtMS)
	switch e.Event {
	case "live":
		r.begun = at
	case "gone":
		r.leave(e.Episode, at)
		delete(r.rows, e.Episode)
	case "shown":
		r.leave(e.Episode, at)
		if !r.to.IsZero() && at.After(r.to) {
			delete(r.rows, e.Episode)
			return
		}
		w := &row{revision: revision{e.Episode, e.Revision}, shown: at, begun: r.begun}
		var ok bool
		w.start, ok = r.bus.start(w.revision)
		r.rows[e.Episode] = w
		if r.from.IsZero() || at.Before(r.from) {
			return
		}
		r.Shown++
		if ok {
			r.count(w)
			return
		}
		w.look = lookup{Episode: e.Episode, Revision: e.Revision, Shown: at.UTC(), Reported: now.UTC()}
		if !r.begun.IsZero() {
			w.look.SinceS = at.Sub(r.begun).Seconds()
		}
		w.look.Newest, w.look.NewestExpires = r.bus.newest(e.Episode)
		r.pending = append(r.pending, w)
	}
}

// count sorts a revision that the bus knows.
func (r *renders) count(w *row) {
	switch {
	case w.begun.IsZero() || w.start.seen.Before(w.begun):
		r.Snapshots++
	case !w.start.timed:
		r.Refreshes++
	default:
		r.Timed++
		latency := w.shown.Sub(w.start.source)
		r.Latency.add(latency)
		hour := w.shown.Unix() / 3600
		if r.Hours[hour] == nil {
			r.Hours[hour] = newHistogram(r.exact...)
		}
		r.Hours[hour].add(latency)
	}
}

// settle does the second lookups that are due. The lines of the probe drive
// it: a row leaves the page within seconds, long before the bus forgets.
func (r *renders) settle(now time.Time) {
	for len(r.pending) > 0 && now.Sub(r.pending[0].look.Reported) >= lookAgain {
		r.second(r.pending[0])
		r.pending = r.pending[1:]
	}
}

// second looks a pending revision up again, and counts it.
func (r *renders) second(w *row) {
	w.start, w.look.Found = r.bus.start(w.revision)
	kept := &r.Unknown
	switch {
	case w.look.Found:
		kept = &r.FoundLate
		w.look.Calculated, w.look.OnBus = w.start.calculated.UTC(), w.start.seen.UTC()
		r.FoundLate++
		r.count(w)
		if !w.left.IsZero() {
			r.expired(w)
		}
	case w.begun.IsZero() || !w.shown.After(w.begun.Add(firstRows)):
		r.Snapshots++
	default:
		r.Unknown++
	}
	if *kept <= maxLookups {
		r.Lookups = append(r.Lookups, w.look)
		line, _ := json.Marshal(w.look)
		log.Printf("the page showed a revision that the bus did not know: %s", line)
	}
}

// leave ends the time of a row on the page.
func (r *renders) leave(episode string, at time.Time) {
	if w := r.rows[episode]; w != nil {
		w.left = at
		r.expired(w)
	}
}

// expired checks how long the revision of a row that left was valid. Of a
// row that outlasts the window, only the time within it counts.
func (r *renders) expired(w *row) {
	at := w.left
	if r.from.IsZero() || at.Before(r.from) {
		return
	}
	if !r.to.IsZero() && at.After(r.to) {
		at = r.to
	}
	if !w.start.expires.IsZero() && at.After(w.start.expires.Add(clockTick)) {
		r.Expired++
	}
}

// browser is the measuring browser with an account of its own.
type browser struct {
	client  *client // for its login
	account *account
	path    string // of Chromium; empty for the one Playwright installed
	renders *renders
	live    atomic.Bool
	holes   []hole
}

// run keeps a page open until ctx ends. It opens a new one with a new login
// as often as the streams log in again.
func (b *browser) run(ctx context.Context) {
	pause(ctx, b.client.turn(b.account))
	down, reason := time.Now(), holeStart
	for ctx.Err() == nil {
		attempt := time.Now()
		b.renders.opened(attempt)
		pageCtx, cancel := context.WithTimeout(ctx, b.client.reloginEvery)
		err := b.page(pageCtx, func(at time.Time) {
			b.holes = append(b.holes, hole{down, at, reason})
			b.live.Store(true)
		})
		planned := pageCtx.Err() != nil
		cancel()
		if b.live.CompareAndSwap(true, false) {
			down, reason = time.Now(), holeRelogin
			if !planned {
				reason = holeLost
			}
		} else if !planned && reason == holeRelogin {
			// The login was planned, this failure was not.
			b.holes = append(b.holes, hole{down, attempt, reason})
			down, reason = attempt, holeLost
		}
		b.account.finish(errRelogin)
		if !planned {
			log.Printf("the browser ended: %v", err)
			pause(ctx, time.Second)
		}
	}
}

// page runs the probe until ctx ends.
func (b *browser) page(ctx context.Context, live func(time.Time)) error {
	sess, err := b.client.signIn(ctx, b.account)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", probeScript, b.client.base+"/")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LOAD_CHROMIUM_PATH=" + b.path}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	// The probe ends with its input, and closes Chromium first.
	cmd.Cancel = in.Close
	cmd.WaitDelay = 15 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if _, err := io.WriteString(in, sess.token+"\n"); err != nil {
		log.Printf("the browser took no session: %v", err)
	}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		var e probeEvent
		if json.Unmarshal(lines.Bytes(), &e) != nil {
			continue
		}
		if e.Event == "live" {
			live(time.UnixMilli(e.AtMS))
		}
		b.renders.event(e, time.Now())
	}
	return cmd.Wait()
}
