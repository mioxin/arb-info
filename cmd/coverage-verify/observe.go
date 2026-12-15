package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/projection"
	"github.com/mioxin/arb-info/internal/signals"
)

// busObserver records what crosses NATS: book states (per market readiness
// and recoveries) and every lifecycle message as it is published to the
// SIGNALS subjects.
type busObserver struct {
	subs []*nats.Subscription

	mu        sync.Mutex
	markets   map[string]*marketSeen // venue|asset
	newStates int64                  // book states that are not re-announcements
	pubs      []published
}

// marketSeen is one market's history on the book subjects. A reconnect
// gives the book a new epoch; a gap invalidates it with reason "gap".
type marketSeen struct {
	firstEpoch, lastEpoch string
	lastVersion           int64
	gapEpoch              string // a gap is open under this epoch
	ready                 bool
	reconnectRecovered    bool        // ready again under a later epoch
	gapRecovered          bool        // ready again after a gap, same epoch
	invalid               []time.Time // when a not-ready state arrived
}

// published is one lifecycle message seen on its subject.
type published struct {
	at        time.Time
	kind      string // upsert, withdraw or epoch
	partition string
	epoch     int64
}

func startBus(ctx context.Context, nc *nats.Conn) (*busObserver, error) {
	b := &busObserver{markets: map[string]*marketSeen{}}
	for subject, handle := range map[string]nats.MsgHandler{
		"book.state.v1.>": b.onBook,
		"signal.*.v1.*":   b.onSignal,
	} {
		sub, err := nc.Subscribe(subject, handle)
		if err != nil {
			b.stop()
			return nil, err
		}
		// Bounded, but far above what the run publishes between handler
		// calls, so nothing is dropped as a slow consumer.
		if err := sub.SetPendingLimits(1<<20, 1<<30); err != nil {
			b.stop()
			return nil, err
		}
		b.subs = append(b.subs, sub)
	}
	return b, nc.FlushWithContext(ctx)
}

// dropped sums the messages the client dropped for the subscriptions.
func (b *busObserver) dropped() (int, error) {
	n := 0
	for _, s := range b.subs {
		d, err := s.Dropped()
		if err != nil {
			return 0, err
		}
		n += d
	}
	return n, nil
}

// natsErrors keeps the errors the NATS client reports outside any call
// (a slow consumer drops messages), so none passes silently.
type natsErrors struct {
	mu   sync.Mutex
	errs []string
}

func (e *natsErrors) record(_ *nats.Conn, sub *nats.Subscription, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	subject := ""
	if sub != nil {
		subject = sub.Subject + ": "
	}
	e.errs = append(e.errs, subject+err.Error())
}

func (e *natsErrors) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.errs)
}

// observerComplete fails the run when the bus observer lost messages.
func (h *harness) observerComplete(context.Context) (string, error) {
	dropped, err := h.bus.dropped()
	if err != nil {
		return "", err
	}
	errs := h.natsErrs.all()
	obs := fmt.Sprintf("%d dropped messages, %d asynchronous NATS errors", dropped, len(errs))
	if dropped > 0 || len(errs) > 0 {
		return obs, fmt.Errorf("the observer lost messages: %v", errs)
	}
	return obs, nil
}

func (b *busObserver) stop() {
	if b == nil {
		return
	}
	for _, s := range b.subs {
		_ = s.Unsubscribe()
	}
}

func (b *busObserver) onBook(m *nats.Msg) {
	var st book.State
	if json.Unmarshal(m.Data, &st) != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key := st.Venue + "|" + st.BaseAssetID
	ms := b.markets[key]
	if ms == nil {
		ms = &marketSeen{firstEpoch: st.Epoch}
		b.markets[key] = ms
	}
	if st.Epoch != ms.lastEpoch || st.BookVersion != ms.lastVersion {
		b.newStates++
		ms.lastEpoch, ms.lastVersion = st.Epoch, st.BookVersion
	}
	switch {
	case st.Quality == book.QualityReady:
		ms.ready = true
		ms.reconnectRecovered = ms.reconnectRecovered || st.Epoch != ms.firstEpoch
		if ms.gapEpoch == st.Epoch {
			ms.gapRecovered, ms.gapEpoch = true, ""
		}
	case st.Reason == "gap":
		ms.gapEpoch = st.Epoch
		ms.invalid = append(ms.invalid, time.Now())
	default:
		ms.invalid = append(ms.invalid, time.Now())
	}
}

func (b *busObserver) onSignal(m *nats.Msg) {
	tokens := strings.Split(m.Subject, ".")
	if len(tokens) != 4 {
		return
	}
	var body struct {
		Epoch string `json:"epoch"`
	}
	_ = json.Unmarshal(m.Data, &body)
	p := published{at: time.Now(), kind: tokens[1], partition: tokens[3], epoch: signals.ParseEpoch(body.Epoch)}
	b.mu.Lock()
	b.pubs = append(b.pubs, p)
	b.mu.Unlock()
}

// marketsByVenue returns a copy of the market records grouped by venue.
func (b *busObserver) marketsByVenue() map[string]map[string]marketSeen {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]map[string]marketSeen{}
	for key, ms := range b.markets {
		venue, asset, _ := strings.Cut(key, "|")
		if out[venue] == nil {
			out[venue] = map[string]marketSeen{}
		}
		out[venue][asset] = *ms
	}
	return out
}

// messages returns the lifecycle messages seen in [from, to) that match.
func (b *busObserver) messages(from, to time.Time, match func(published) bool) []published {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []published
	for _, p := range b.pubs {
		if !p.at.Before(from) && p.at.Before(to) && match(p) {
			out = append(out, p)
		}
	}
	return out
}

// invalidBetween reports whether a market published a not-ready book
// state within [from, to].
func (b *busObserver) invalidBetween(venue, asset string, from, to time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	ms := b.markets[venue+"|"+asset]
	if ms == nil {
		return false
	}
	for _, at := range ms.invalid {
		if !at.Before(from) && !at.After(to) {
			return true
		}
	}
	return false
}

func (b *busObserver) states() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.newStates
}

// logEntry is one projection log entry; Change is kept for withdrawals.
type logEntry struct {
	at       time.Time
	epoch    string // projection epoch
	view     string
	cursor   int64
	episode  string
	withdraw bool
	change   json.RawMessage
}

// logTail follows the Redis projection log for the whole run. A Redis
// restart creates a new projection epoch whose log starts over, so after
// any read error the tail re-reads the head and starts from the beginning
// of a new epoch.
type logTail struct {
	store  *projection.Redis
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	entries []logEntry
}

func startLogTail(ctx context.Context, store *projection.Redis) *logTail {
	ctx, cancel := context.WithCancel(ctx)
	t := &logTail{store: store, cancel: cancel, done: make(chan struct{})}
	go t.run(ctx)
	return t
}

func (t *logTail) stop() {
	if t != nil {
		t.cancel()
		<-t.done
	}
}

func (t *logTail) run(ctx context.Context) {
	defer close(t.done)
	epoch, after, synced := "", int64(0), false
	for ctx.Err() == nil {
		if !synced {
			head, _, err := t.store.Head(ctx)
			if err != nil {
				_ = sleep(ctx, 100*time.Millisecond)
				continue
			}
			if head != epoch {
				epoch, after = head, 0
			}
			synced = true
		}
		entries, err := t.store.Tail(ctx, after, time.Second)
		if err != nil || len(entries) == 0 {
			// Re-read the head after an error or a quiet second, so a
			// restart is noticed even without a broken connection.
			synced = false
			continue
		}
		now := time.Now()
		t.mu.Lock()
		for _, e := range entries {
			if e.Epoch != epoch {
				// Written under a newer epoch than the head we read: the
				// head is re-read before the next tail.
				synced = false
				break
			}
			after = e.Gseq
			le := logEntry{at: now, epoch: e.Epoch, view: e.View, cursor: e.Cursor, episode: e.Episode, withdraw: e.Item == nil}
			if le.withdraw {
				le.change = e.Change
			}
			t.entries = append(t.entries, le)
		}
		t.mu.Unlock()
	}
}

// since returns the entries tailed at or after from that match.
func (t *logTail) since(from time.Time, match func(logEntry) bool) []logEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []logEntry
	for _, e := range t.entries {
		if !e.at.Before(from) && match(e) {
			out = append(out, e)
		}
	}
	return out
}

// backlogSample is both durables' position at one moment.
type backlogSample struct {
	At                int64  `json:"at_ms"`
	HistoryPending    uint64 `json:"history_pending"`
	ProjectionPending uint64 `json:"projection_pending"`
	HistoryFloor      uint64 `json:"history_ack_floor"`
	ProjectionFloor   uint64 `json:"projection_ack_floor"`
}

// backlogSampler reads both consumers once a second.
type backlogSampler struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	samples []backlogSample
}

func startBacklog(ctx context.Context, js jetstream.JetStream) *backlogSampler {
	ctx, cancel := context.WithCancel(ctx)
	s := &backlogSampler{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if sample, err := sampleBacklog(ctx, js); err == nil {
				s.mu.Lock()
				s.samples = append(s.samples, sample)
				s.mu.Unlock()
			}
		}
	}()
	return s
}

func sampleBacklog(ctx context.Context, js jetstream.JetStream) (backlogSample, error) {
	s := backlogSample{At: time.Now().UnixMilli()}
	for name, dst := range map[string][2]*uint64{
		"history":    {&s.HistoryPending, &s.HistoryFloor},
		"projection": {&s.ProjectionPending, &s.ProjectionFloor},
	} {
		cons, err := js.Consumer(ctx, signals.StreamName, name)
		if err != nil {
			return s, err
		}
		info, err := cons.Info(ctx)
		if err != nil {
			return s, err
		}
		if info.NumAckPending < 0 {
			return s, errors.New("negative ack pending")
		}
		*dst[0], *dst[1] = info.NumPending+uint64(info.NumAckPending), info.AckFloor.Stream
	}
	return s, nil
}

func (s *backlogSampler) stop() {
	if s != nil {
		s.cancel()
		<-s.done
	}
}

func (s *backlogSampler) all() []backlogSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]backlogSample(nil), s.samples...)
}
