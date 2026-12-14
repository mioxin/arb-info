package projection

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Wire frame types of the v1 stream contract.
const (
	frameSnapshot = "stream.snapshot.v1"
	frameChange   = "stream.change.v1"
)

// Snapshot is a stream.snapshot.v1 frame for one view.
type Snapshot struct {
	Type    string            `json:"type"`
	Epoch   string            `json:"epoch"`
	Cursor  int64             `json:"cursor"`
	Signals []json.RawMessage `json:"signals"`
}

type change struct {
	Type   string          `json:"type"`
	Epoch  string          `json:"epoch"`
	Cursor int64           `json:"cursor"`
	Change json.RawMessage `json:"change"`
}

// MirrorConfig tunes a mirror.
type MirrorConfig struct {
	// Block is the longest wait of one tail read.
	Block time.Duration
	// Retry is the pause after a failed read before resynchronizing.
	Retry time.Duration
	// SubscriberBuffer bounds the frames queued for one subscriber; a
	// subscriber that falls further behind is disconnected.
	SubscriberBuffer int
	// Now is the clock that decides expiry; expired signals are dropped
	// from the mirror and never served.
	Now    func() int64
	Logger *slog.Logger
}

// Mirror keeps a local copy of a Source and fans its changes out to
// subscribers of individual views.
type Mirror struct {
	src    Source
	cfg    MirrorConfig
	logger *slog.Logger

	mu    sync.Mutex
	state State
	ready bool
	subs  map[*Subscription]struct{}
}

// Subscription receives frames for one view: first the snapshot, then the
// view's changes in cursor order, and a replacement snapshot after every
// resynchronization. Frames is closed when the subscription ends; a
// closure without Close means the subscriber fell behind.
type Subscription struct {
	view   string
	now    func() int64
	frames chan []byte
	closed bool
	m      *Mirror
}

// Frames delivers encoded frames.
func (s *Subscription) Frames() <-chan []byte { return s.frames }

// Close ends the subscription.
func (s *Subscription) Close() {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	s.m.dropLocked(s)
}

// NewMirror returns a mirror that is not ready until its first snapshot.
func NewMirror(src Source, cfg MirrorConfig) *Mirror {
	if cfg.Now == nil {
		cfg.Now = func() int64 { return time.Now().UnixMilli() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Mirror{src: src, cfg: cfg, logger: logger, subs: map[*Subscription]struct{}{}}
}

// Ready reports whether the mirror holds a current snapshot.
func (m *Mirror) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ready
}

// Run loads a snapshot and follows the log until ctx ends. Any read error,
// skipped entry or epoch change replaces the state with a fresh snapshot
// and sends every subscriber a replacement snapshot.
func (m *Mirror) Run(ctx context.Context) error {
	resync := true
	for ctx.Err() == nil {
		if resync {
			if err := m.resync(ctx); err != nil {
				m.logger.Warn("projection snapshot failed", "error", err)
				m.setReady(false)
				sleep(ctx, m.cfg.Retry)
				continue
			}
			resync = false
		}
		m.mu.Lock()
		after := m.state.Gseq
		m.mu.Unlock()
		entries, err := m.src.Tail(ctx, after, m.cfg.Block)
		if err != nil {
			if ctx.Err() == nil {
				m.logger.Warn("projection tail failed; resynchronizing", "error", err)
				sleep(ctx, m.cfg.Retry)
			}
			resync = true
			continue
		}
		if len(entries) == 0 {
			// An idle log can hide a restarted store: confirm the epoch.
			resync = m.headMoved(ctx)
		} else {
			resync = !m.apply(entries)
		}
		m.dropExpired()
	}
	return nil
}

// headMoved reports a store whose epoch or sequence no longer matches the
// mirror although the tail returned nothing.
func (m *Mirror) headMoved(ctx context.Context) bool {
	epoch, gseq, err := m.src.Head(ctx)
	if err != nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return epoch != m.state.Epoch || gseq != m.state.Gseq
}

// dropExpired forgets signals past their inclusive expiry. Subscribers
// already hide them by the same rule, so no frame is sent.
func (m *Mirror) dropExpired() {
	now := m.cfg.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, it := range m.state.Active {
		if it.ExpiresAtMS < now {
			delete(m.state.Active, id)
		}
	}
}

func (m *Mirror) resync(ctx context.Context) error {
	st, err := m.src.Snapshot(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state, m.ready = st, true
	for sub := range m.subs {
		m.sendLocked(sub, m.snapshotLocked(sub.view, sub.now()))
	}
	return nil
}

// apply advances the state; it reports false when continuity broke.
func (m *Mirror) apply(entries []Entry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		if e.Epoch != m.state.Epoch || e.Gseq != m.state.Gseq+1 {
			return false
		}
		m.state.Gseq = e.Gseq
		m.state.Cursors[e.View] = e.Cursor
		if e.Item != nil {
			m.state.Active[e.Episode] = *e.Item
		} else {
			delete(m.state.Active, e.Episode)
		}
		frame, err := json.Marshal(change{Type: frameChange, Epoch: e.Epoch, Cursor: e.Cursor, Change: e.Change})
		if err != nil {
			m.logger.Error("encode change frame", "error", err)
			return false
		}
		for sub := range m.subs {
			if sub.view == e.View {
				m.sendLocked(sub, frame)
			}
		}
	}
	return true
}

// View returns the current snapshot of one view. ok is false while the
// mirror has no snapshot.
func (m *Mirror) View(view string, nowMS int64) (frame []byte, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return nil, false
	}
	return m.snapshotLocked(view, nowMS), true
}

// Subscribe attaches a subscriber to one view. The snapshot is the first
// frame, taken under the same lock that orders changes, so no change falls
// between the snapshot and the subscription.
func (m *Mirror) Subscribe(view string, now func() int64) (*Subscription, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return nil, false
	}
	sub := &Subscription{view: view, now: now, frames: make(chan []byte, m.cfg.SubscriberBuffer), m: m}
	m.subs[sub] = struct{}{}
	m.sendLocked(sub, m.snapshotLocked(view, now()))
	return sub, true
}

// snapshotLocked renders a view sorted by episode ID, without signals
// past their inclusive expiry.
func (m *Mirror) snapshotLocked(view string, nowMS int64) []byte {
	ids := make([]string, 0, len(m.state.Active))
	for id, it := range m.state.Active {
		if it.View == view && it.ExpiresAtMS >= nowMS {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	snap := Snapshot{Type: frameSnapshot, Epoch: m.state.Epoch, Cursor: m.state.Cursors[view], Signals: make([]json.RawMessage, 0, len(ids))}
	for _, id := range ids {
		snap.Signals = append(snap.Signals, m.state.Active[id].Signal)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(snap); err != nil {
		m.logger.Error("encode snapshot frame", "error", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func (m *Mirror) sendLocked(sub *Subscription, frame []byte) {
	select {
	case sub.frames <- frame:
	default:
		m.logger.Warn("projection subscriber too slow; disconnecting", "view", sub.view)
		m.dropLocked(sub)
	}
}

func (m *Mirror) dropLocked(sub *Subscription) {
	if sub.closed {
		return
	}
	sub.closed = true
	delete(m.subs, sub)
	close(sub.frames)
}

func (m *Mirror) setReady(ready bool) {
	m.mu.Lock()
	m.ready = ready
	m.mu.Unlock()
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
