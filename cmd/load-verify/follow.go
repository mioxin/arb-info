package main

import (
	"encoding/json"
	"fmt"
	"hash/maphash"
	"maps"
	"sync"
	"time"

	"github.com/mioxin/arb-info/internal/signals"
)

// leg is one side of a signal: the book state it was priced on.
type leg struct {
	Venue        string `json:"venue"`
	BookEpoch    string `json:"book_epoch"`
	BookVersion  int64  `json:"book_version"`
	SourceTimeMS int64  `json:"source_time_ms"`
}

// upsert is what the measurement needs of a revision of a signal.
type upsert struct {
	EpisodeID      string `json:"episode_id"`
	Revision       int64  `json:"revision"`
	PresetVersion  string `json:"preset_version"`
	RequestedQuote string `json:"requested_quote"`
	FirstSeenMS    int64  `json:"first_seen_ms"`
	CalculatedAtMS int64  `json:"calculated_at_ms"`
	ExpiresAtMS    int64  `json:"expires_at_ms"`
	Buy            leg    `json:"buy"`
	Sell           leg    `json:"sell"`
}

// source is the moment the latency of a revision starts: the latest source
// time among the legs whose book is new since prev, the revision before it.
// ok is false for a refresh, which repeats known books.
func (s upsert) source(prev *upsert) (at time.Time, ok bool) {
	var ms int64
	add := func(l leg, before func(*upsert) leg) {
		if prev != nil {
			b := before(prev)
			if l.BookEpoch == b.BookEpoch && l.BookVersion == b.BookVersion {
				return
			}
		}
		ms = max(ms, l.SourceTimeMS)
		ok = true
	}
	add(s.Buy, func(p *upsert) leg { return p.Buy })
	add(s.Sell, func(p *upsert) leg { return p.Sell })
	return time.UnixMilli(ms), ok
}

// mutation is one published lifecycle event, on the bus or in a change
// frame: an upsert has a signal, a withdrawal names the episode.
type mutation struct {
	Type      string  `json:"type"`
	Signal    *upsert `json:"signal"`
	EpisodeID string  `json:"episode_id"`
	Revision  int64   `json:"revision"`
}

// frame is a stream frame, or the REST snapshot, which has the same form.
type frame struct {
	Type    string   `json:"type"`
	Epoch   string   `json:"epoch"`
	Cursor  int64    `json:"cursor"`
	Signals []upsert `json:"signals"`
	Change  mutation `json:"change"`
}

func (f *frame) snapshot() bool { return f.Type == "stream.snapshot.v1" }

func decodeFrame(raw []byte) (*frame, error) {
	f := new(frame)
	if err := json.Unmarshal(raw, f); err != nil {
		return nil, err
	}
	switch {
	case f.snapshot():
	case f.Type == "stream.change.v1" && f.Change.Type == signals.TypeUpsert && f.Change.Signal != nil:
	case f.Type == "stream.change.v1" && f.Change.Type == signals.TypeWithdraw && f.Change.EpisodeID != "":
	default:
		return nil, fmt.Errorf("unexpected frame %q with change %q", f.Type, f.Change.Type)
	}
	return f, nil
}

// frameCache decodes a frame once for all streams of a view, which receive
// the same bytes. Otherwise decoding would make the client the slowest
// part. The cached frames are shared and must not be changed.
type frameCache struct {
	seed maphash.Seed

	mu       sync.Mutex
	new, old map[uint64]*frame
}

// cacheSize is more than the frames a stream can lag behind the others.
const cacheSize = 4096

func newFrameCache() *frameCache {
	return &frameCache{seed: maphash.MakeSeed(), new: map[uint64]*frame{}}
}

func (c *frameCache) decode(raw []byte) (*frame, error) {
	key := maphash.Bytes(c.seed, raw)
	c.mu.Lock()
	f := c.new[key]
	if f == nil {
		f = c.old[key]
	}
	c.mu.Unlock()
	if f != nil {
		return f, nil
	}
	f, err := decodeFrame(raw)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.new) >= cacheSize {
		c.old, c.new = c.new, map[uint64]*frame{}
	}
	c.new[key] = f
	return f, nil
}

// events counts what one or more streams received while measuring.
type events struct {
	Snapshots   int64 `json:"snapshots"`
	Upserts     int64 `json:"upserts"`
	Withdrawals int64 `json:"withdrawals"`
	Timed       int64 `json:"timed"`
	// Refreshes repeat known books and are not timed.
	Refreshes int64 `json:"refreshes"`
	// Skipped is the number of revisions missing between two received ones.
	Skipped int64 `json:"skipped_revisions"`
	// CursorBreaks are frames that did not continue the cursor; the stream
	// then starts again from a snapshot.
	CursorBreaks int64 `json:"cursor_breaks"`
	// Invalid events cannot be decoded, repeat an old revision, or carry a
	// source time in the future.
	Invalid      int64 `json:"invalid"`
	FutureSource int64 `json:"future_source_time"` // part of Invalid
	// LateExpired upserts arrived after their signal had expired. They are
	// timed; a client must not show them.
	LateExpired int64 `json:"expired_on_arrival"`
	// TimedCurrent are the timed events that had not expired.
	TimedCurrent int64 `json:"timed_current"`
	// ExpiredShown are signals a server answer held although they had
	// expired before the request.
	ExpiredShown int64 `json:"expired_shown"`
}

func (e *events) add(o events) {
	e.Snapshots += o.Snapshots
	e.Upserts += o.Upserts
	e.Withdrawals += o.Withdrawals
	e.Timed += o.Timed
	e.Refreshes += o.Refreshes
	e.Skipped += o.Skipped
	e.CursorBreaks += o.CursorBreaks
	e.Invalid += o.Invalid
	e.FutureSource += o.FutureSource
	e.LateExpired += o.LateExpired
	e.TimedCurrent += o.TimedCurrent
	e.ExpiredShown += o.ExpiredShown
}

// latencies are the timed events of one or more streams. Engine and
// Delivery split the whole at the engine's calculated_at_ms.
type latencies struct {
	exact    []int64 // bounds that decide a rule
	Total    *histogram
	Engine   *histogram
	Delivery *histogram
	Hours    map[int64]*histogram // Total by hour of the Unix epoch
}

func newLatencies(exact ...int64) *latencies {
	return &latencies{exact: exact, Total: newHistogram(exact...), Engine: newHistogram(), Delivery: newHistogram(), Hours: map[int64]*histogram{}}
}

func (l *latencies) add(source, calculated, at time.Time) {
	l.addTotal(at.Sub(source), at)
	l.Engine.add(calculated.Sub(source))
	l.Delivery.add(at.Sub(calculated))
}

func (l *latencies) addTotal(d time.Duration, at time.Time) {
	l.Total.add(d)
	l.hour(at.Unix() / 3600).add(d)
}

func (l *latencies) hour(h int64) *histogram {
	if l.Hours[h] == nil {
		l.Hours[h] = newHistogram(l.exact...)
	}
	return l.Hours[h]
}

func (l *latencies) merge(o *latencies) {
	l.Total.merge(o.Total)
	l.Engine.merge(o.Engine)
	l.Delivery.merge(o.Delivery)
	for h := range maps.Keys(o.Hours) {
		l.hour(h).merge(o.Hours[h])
	}
}

// follower checks the frames of one stream in order and times its events.
// It belongs to one goroutine.
type follower struct {
	events    events
	latencies *latencies

	epoch      string
	cursor     int64
	snapshotAt time.Time
	episodes   map[string]*upsert // the last revision of each open episode
}

func newFollower(exact ...int64) *follower {
	return &follower{latencies: newLatencies(exact...)}
}

// connecting forgets the state: the next frame must be a snapshot.
func (f *follower) connecting() { f.episodes = nil }

// receive applies a frame that arrived at a moment. asked is when the
// connection was requested. With count false the frame only moves the
// state. The result is false when the stream has to start again.
func (f *follower) receive(fr *frame, asked, at time.Time, count bool) bool {
	var ev events
	ok := f.apply(fr, asked, at, count, &ev)
	if count {
		f.events.add(ev)
	}
	return ok
}

func (f *follower) apply(fr *frame, asked, at time.Time, count bool, ev *events) bool {
	if fr.snapshot() {
		ev.Snapshots++
		// Only the first snapshot was surely built after the request; a
		// later one may have waited in a buffer.
		if f.episodes == nil {
			ev.ExpiredShown += expired(fr.Signals, asked)
		}
		f.epoch, f.cursor, f.snapshotAt = fr.Epoch, fr.Cursor, at
		f.episodes = map[string]*upsert{}
		for i := range fr.Signals {
			f.episodes[fr.Signals[i].EpisodeID] = &fr.Signals[i]
		}
		return true
	}
	if f.episodes == nil || fr.Epoch != f.epoch || fr.Cursor != f.cursor+1 {
		ev.CursorBreaks++
		return false
	}
	f.cursor = fr.Cursor
	if fr.Change.Signal == nil {
		ev.Withdrawals++
		if prev := f.episodes[fr.Change.EpisodeID]; prev != nil {
			ev.Skipped += max(0, fr.Change.Revision-prev.Revision-1)
		}
		delete(f.episodes, fr.Change.EpisodeID)
		return true
	}

	s := fr.Change.Signal
	ev.Upserts++
	prev := f.episodes[s.EpisodeID]
	f.episodes[s.EpisodeID] = s
	switch {
	case prev == nil && s.FirstSeenMS > f.snapshotAt.UnixMilli():
		ev.Skipped += s.Revision - 1
	case prev == nil: // open since before the snapshot, which left it out as expired
	case s.Revision <= prev.Revision:
		ev.Invalid++
		return true
	default:
		ev.Skipped += s.Revision - prev.Revision - 1
	}
	late := s.ExpiresAtMS < at.UnixMilli()
	if late {
		ev.LateExpired++
	}
	source, isNew := s.source(prev)
	switch {
	case !isNew:
		ev.Refreshes++
	case source.After(at):
		ev.Invalid++
		ev.FutureSource++
	default:
		ev.Timed++
		if !late {
			ev.TimedCurrent++
		}
		if count {
			f.latencies.add(source, time.UnixMilli(s.CalculatedAtMS), at)
		}
	}
	return true
}

// expired counts the signals whose inclusive expiry lies before a moment.
func expired(shown []upsert, at time.Time) (n int64) {
	for _, s := range shown {
		if s.ExpiresAtMS < at.UnixMilli() {
			n++
		}
	}
	return n
}
