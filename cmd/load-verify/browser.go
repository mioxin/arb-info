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
	// busLag is how long a line of the probe waits until it is handled: the
	// page and this program receive a revision on separate ways, and the page
	// can be first.
	busLag = time.Second
	// maxUnknown bounds the unknown revisions that are kept one by one.
	maxUnknown = 100
)

// renders is what the browser showed in the window. Its events count by the
// time of their frame.
type renders struct {
	Shown     int64             `json:"shown_revisions"`
	Timed     int64             `json:"timed"`
	Refreshes int64             `json:"refreshes"`
	Snapshots int64             `json:"from_snapshot"`     // rows of a page that just opened; not timed
	Unknown   int64             `json:"unknown"`           // revisions not on the bus, or shown before they were calculated
	Unknowns  []unknownRevision `json:"unknown_revisions"` // the first of them
	// BusBehind is how long after the line of the probe the bus delivered a
	// revision, for those that were behind.
	BusBehind *histogram           `json:"bus_behind_page"`
	Expired   int64                `json:"expired_shown"`
	Latency   *histogram           `json:"exchange_to_render"`
	Hours     map[int64]*histogram `json:"-"`
	exact     []int64

	bus *bus

	mu       sync.Mutex
	from, to time.Time        // the window; zero while unknown
	rows     map[string]start // the rows on the page
	begun    time.Time        // when the page went live
	lines    []line           // not handled yet, oldest first
}

// line is a line of the probe and when it arrived.
type line struct {
	probeEvent
	arrived time.Time
}

// unknownRevision tells about a revision that the page should not have shown.
type unknownRevision struct {
	Episode  string    `json:"episode"`
	Revision int64     `json:"revision"`
	Shown    time.Time `json:"shown_at"`    // its frame
	Reported time.Time `json:"reported_at"` // when the line of the probe arrived
	SinceS   float64   `json:"page_live_s"` // age of the page at the frame
	// Calculated is set when the revision came to the bus after all.
	Calculated time.Time `json:"calculated_at,omitzero"`
	// The newest revision of the episode the bus knew busLag later; 0 for
	// none.
	Newest        int64     `json:"newest_revision"`
	NewestExpires time.Time `json:"newest_expires_at,omitzero"`
}

func newRenders(b *bus, exact ...int64) *renders {
	return &renders{
		Latency: newHistogram(exact...), Hours: map[int64]*histogram{}, exact: exact,
		bus: b, rows: map[string]start{}, Unknowns: []unknownRevision{}, BusBehind: newHistogram(),
	}
}

// probeEvent is a line of the probe.
type probeEvent struct {
	Event    string `json:"event"`
	Episode  string `json:"episode"`
	Revision int64  `json:"revision"`
	AtMS     int64  `json:"at_ms"`
}

// opened forgets the rows of the page before, once its lines are handled.
func (r *renders) opened(now time.Time) {
	r.event(probeEvent{Event: "opened"}, now)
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
	for _, l := range r.lines {
		r.handle(l)
	}
	r.lines = nil
	for episode := range r.rows {
		r.leave(episode, r.to)
	}
}

// event takes a line of the probe, which arrived now, and handles the lines
// that have waited long enough. No timer is needed: a live page removes
// each row within seconds, which gives another line. The last lines of a
// frozen page wait until finish, when the bus may have forgotten them.
func (r *renders) event(e probeEvent, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line{e, now})
	for now.Sub(r.lines[0].arrived) >= busLag {
		r.handle(r.lines[0])
		r.lines = r.lines[1:]
	}
}

func (r *renders) handle(l line) {
	at := time.UnixMilli(l.AtMS)
	switch l.Event {
	case "opened":
		r.rows, r.begun = map[string]start{}, time.Time{}
	case "live":
		r.begun = at
	case "gone":
		r.leave(l.Episode, at)
		delete(r.rows, l.Episode)
	case "shown":
		r.leave(l.Episode, at)
		if !r.to.IsZero() && at.After(r.to) {
			delete(r.rows, l.Episode)
			return
		}
		s, ok := r.bus.start(revision{l.Episode, l.Revision})
		if !ok {
			// No signal is valid that long, so only a frozen page keeps the row
			// until then.
			s.expires = at.Add(remember)
		}
		r.rows[l.Episode] = s
		if r.from.IsZero() || at.Before(r.from) {
			return
		}
		r.Shown++
		if behind := s.seen.Sub(l.arrived); ok && behind > 0 {
			r.BusBehind.add(behind)
		}
		switch {
		case !ok && !r.begun.IsZero() && at.After(r.begun.Add(firstRows)), s.calculated.After(at):
			r.Unknown++
			r.record(l, s)
		case !ok || r.begun.IsZero() || s.seen.Before(r.begun):
			r.Snapshots++
		case !s.timed:
			r.Refreshes++
		default:
			r.Timed++
			r.Latency.add(at.Sub(s.source))
			hour := at.Unix() / 3600
			if r.Hours[hour] == nil {
				r.Hours[hour] = newHistogram(r.exact...)
			}
			r.Hours[hour].add(at.Sub(s.source))
		}
	}
}

// record keeps and logs an unknown revision.
func (r *renders) record(l line, s start) {
	if len(r.Unknowns) == maxUnknown {
		return
	}
	at := time.UnixMilli(l.AtMS)
	u := unknownRevision{Episode: l.Episode, Revision: l.Revision, Shown: at.UTC(), Reported: l.arrived.UTC()}
	if !r.begun.IsZero() {
		u.SinceS = at.Sub(r.begun).Seconds()
	}
	if !s.calculated.IsZero() {
		u.Calculated = s.calculated.UTC()
	}
	u.Newest, u.NewestExpires = r.bus.newest(l.Episode)
	r.Unknowns = append(r.Unknowns, u)
	raw, _ := json.Marshal(u)
	log.Printf("the page showed a revision unknown to the bus: %s", raw)
}

// leave checks how long the revision that a row showed until now was valid.
// Of a row that outlasts the window, only the time within it counts.
func (r *renders) leave(episode string, at time.Time) {
	if r.from.IsZero() || at.Before(r.from) {
		return
	}
	if !r.to.IsZero() && at.After(r.to) {
		at = r.to
	}
	if s := r.rows[episode]; !s.expires.IsZero() && at.After(s.expires.Add(clockTick)) {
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
