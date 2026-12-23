package main

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/topology"
)

// remember is how long the bus keeps the start of a revision for the
// browser, which reports it at most some seconds later.
const remember = 30 * time.Second

// bus observes NATS: what the engines published, against which the clients'
// events are compared, and how long each market had no usable book.
type bus struct {
	subs []*nats.Subscription

	mu       sync.Mutex
	counting bool
	views    map[topology.View]*published
	episodes map[string]*upsert
	markets  map[string]*market
	// starts holds the recent upserts of the browser's view.
	browserView topology.View
	starts      map[revision]start
	pruned      time.Time
	unreadable  int // messages
}

// published counts the events of one view in the window.
type published struct {
	Upserts int64
	Skipped int64 // revisions that never appeared
}

// market is the time in the window without a usable book.
type market struct {
	usable bool
	since  time.Time // of the last change
	lost   time.Duration
}

type revision struct {
	episode string
	number  int64
}

type start struct {
	source, calculated, seen, expires time.Time
	timed                             bool // false for a refresh
}

func newBus(browserView topology.View) *bus {
	return &bus{
		views: map[topology.View]*published{}, episodes: map[string]*upsert{}, markets: map[string]*market{},
		browserView: browserView, starts: map[revision]start{},
	}
}

func (b *bus) subscribe(nc *nats.Conn) error {
	for subject, handle := range map[string]func([]byte, time.Time){
		lifecycle.BookSubjectPrefix + "*": b.onBook,
		// Every lifecycle type in one subscription, which keeps their order.
		"signal.*.v1.*": b.onMutation,
	} {
		sub, err := nc.Subscribe(subject, func(m *nats.Msg) { handle(m.Data, time.Now()) })
		if err != nil {
			b.close()
			return err
		}
		b.subs = append(b.subs, sub)
		// Some seconds of a burst; a loss is counted by missed.
		if err := sub.SetPendingLimits(1<<16, 1<<28); err != nil {
			b.close()
			return err
		}
	}
	return nc.Flush()
}

func (b *bus) close() {
	for _, s := range b.subs {
		_ = s.Unsubscribe()
	}
}

// missed counts the messages this observer was too slow for or could not
// read.
func (b *bus) missed() (n int, err error) {
	b.mu.Lock()
	n = b.unreadable
	b.mu.Unlock()
	for _, s := range b.subs {
		d, dropErr := s.Dropped()
		n, err = n+d, errors.Join(err, dropErr)
	}
	return n, err
}

// usable counts the markets with a usable book.
func (b *bus) usable() (n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range b.markets {
		if m.usable {
			n++
		}
	}
	return n
}

// begin starts the window.
func (b *bus) begin(at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counting = true
	for _, m := range b.markets {
		m.since, m.lost = at, 0
	}
}

// end closes the window. It returns the events of each view and the share
// of time a market had no usable book; markets that never appeared count as
// lost.
func (b *bus) end(from, at time.Time, markets int) (views map[topology.View]published, coverageLoss float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counting = false
	views = map[topology.View]published{}
	for v, p := range b.views {
		views[v] = *p
	}
	lost := time.Duration(max(0, markets-len(b.markets))) * at.Sub(from)
	for _, m := range b.markets {
		if !m.usable {
			m.lost += at.Sub(m.since)
		}
		lost += m.lost
	}
	return views, lost.Seconds() / (float64(markets) * at.Sub(from).Seconds())
}

func (b *bus) onBook(data []byte, at time.Time) {
	var st struct {
		Venue       string `json:"venue"`
		BaseAssetID string `json:"base_asset_id"`
		Quality     string `json:"quality"`
	}
	err := json.Unmarshal(data, &st)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.unreadable++
		return
	}
	key := st.Venue + "|" + st.BaseAssetID
	m := b.markets[key]
	if m == nil {
		m = &market{since: at}
		b.markets[key] = m
	}
	if usable := st.Quality == book.QualityReady; usable != m.usable {
		if usable {
			m.lost += at.Sub(m.since)
		}
		m.usable, m.since = usable, at
	}
}

func (b *bus) onMutation(data []byte, at time.Time) {
	var m mutation
	err := json.Unmarshal(data, &m)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.unreadable++
		return
	}
	if m.Signal == nil {
		if prev := b.episodes[m.EpisodeID]; prev != nil {
			b.count(viewOf(prev), 0, m.Revision-prev.Revision-1)
			delete(b.episodes, m.EpisodeID)
		}
		return
	}
	s := m.Signal
	prev := b.episodes[s.EpisodeID]
	b.episodes[s.EpisodeID] = s
	skipped := int64(0)
	if prev != nil {
		skipped = s.Revision - prev.Revision - 1
	}
	b.count(viewOf(s), 1, skipped)
	if viewOf(s) == b.browserView {
		source, timed := s.source(prev)
		b.starts[revision{s.EpisodeID, s.Revision}] = start{source, time.UnixMilli(s.CalculatedAtMS), at, time.UnixMilli(s.ExpiresAtMS), timed}
	}
	if at.Sub(b.pruned) > remember {
		b.prune(at)
	}
}

func viewOf(s *upsert) topology.View {
	return topology.View{PresetVersion: s.PresetVersion, RequestedQuote: s.RequestedQuote}
}

func (b *bus) count(v topology.View, upserts, skipped int64) {
	if !b.counting {
		return
	}
	if b.views[v] == nil {
		b.views[v] = &published{}
	}
	b.views[v].Upserts += upserts
	b.views[v].Skipped += max(0, skipped)
}

// prune forgets old revisions, and episodes whose engine went away without
// a withdrawal.
func (b *bus) prune(at time.Time) {
	b.pruned = at
	for r, s := range b.starts {
		if at.Sub(s.seen) > remember {
			delete(b.starts, r)
		}
	}
	for id, s := range b.episodes {
		if at.Sub(time.UnixMilli(s.ExpiresAtMS)) > remember {
			delete(b.episodes, id)
		}
	}
}

// start finds an upsert of the browser's view.
func (b *bus) start(r revision) (start, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.starts[r]
	return s, ok
}

// newest is the last known revision of an episode, and 0 when there is none
// or it was withdrawn.
func (b *bus) newest(episode string) (number int64, expires time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.episodes[episode]; s != nil {
		return s.Revision, time.UnixMilli(s.ExpiresAtMS).UTC()
	}
	return 0, time.Time{}
}
