package book

import (
	"fmt"
	"sort"
)

// Quality mirrors the book.state.v1 quality enum.
const (
	QualityReady   = "ready"
	QualityInvalid = "invalid"
)

// Readiness reasons align with the v1 signal-withdraw vocabulary so a stale
// or damaged book blocks calculations with an explainable cause.
const (
	ReasonSyncing      = "syncing"
	ReasonStaleBook    = "stale_book"
	ReasonInvalidBook  = "invalid_book"
	causeGap           = "gap"
	causeOverflow      = "queue_overflow"
	causeStaleSnapshot = "stale_snapshot"
	causeInterrupt     = "interrupt"
)

// Config identifies the stream and sets the freshness and buffering limits.
type Config struct {
	Mode           string `json:"mode"`
	Venue          string `json:"venue"`
	Instrument     string `json:"instrument"`
	BaseAssetID    string `json:"base_asset_id"`
	QuoteAssetID   string `json:"quote_asset_id"`
	CatalogVersion int64  `json:"catalog_version"`
	Epoch          string `json:"epoch"`
	SequenceKey    string `json:"sequence_key"`
	MaxAgeMS       int64  `json:"max_age_ms"`
	BufferLimit    int    `json:"buffer_limit"`
}

// Snapshot is a full replacement of both sides, carrying the venue's
// lastUpdateId that deltas must bridge from.
type Snapshot struct {
	LastUpdateID uint64
	EventTimeMS  int64
	Bids         []Level
	Asks         []Level
}

// Delta is one depth-difference event covering sequence range [StartSeq, EndSeq].
type Delta struct {
	StartSeq    uint64
	EndSeq      uint64
	EventTimeMS int64
	Bids        []Level
	Asks        []Level
}

// Book holds the applied state of one venue stream. All methods are
// single-goroutine by design: the ingest loop owns the Book and serializes
// access, keeping the recovery rules deterministic.
type Book struct {
	cfg          Config
	ready        bool
	snapshotted  bool
	invalidCause string
	lastUpdateID uint64
	bookVersion  int64
	lastEventMS  int64
	lastReceived int64
	bids, asks   map[string]string
	sides        map[string]map[string]string
	buffer       []bufferedDelta
}

type bufferedDelta struct {
	delta Delta
	at    int64
}

// New returns a Book in the syncing state, awaiting its first snapshot.
func New(cfg Config) *Book {
	if cfg.BufferLimit <= 0 {
		cfg.BufferLimit = 1024
	}
	if cfg.Mode == "" {
		cfg.Mode = "synthetic"
	}
	if cfg.SequenceKey == "" {
		cfg.SequenceKey = cfg.Venue
	}
	return &Book{
		cfg:   cfg,
		sides: map[string]map[string]string{"bids": {}, "asks": {}},
	}
}

// ApplySnapshot replaces both sides and drains buffered deltas that the
// snapshot already covers, bridging from lastUpdateId+1 inside [U,u].
func (b *Book) ApplySnapshot(s Snapshot, receivedAtMS int64) error {
	if err := validateSide(s.Bids, "bids"); err != nil {
		return err
	}
	if err := validateSide(s.Asks, "asks"); err != nil {
		return err
	}
	b.sides["bids"] = sideMap(s.Bids)
	b.sides["asks"] = sideMap(s.Asks)
	b.lastUpdateID = s.LastUpdateID
	b.lastEventMS = s.EventTimeMS
	b.lastReceived = receivedAtMS
	b.bookVersion++
	b.ready = false
	b.invalidCause = ""
	b.snapshotted = true
	b.buffer = trimBuffered(b.buffer, s.LastUpdateID)
	return b.drainBuffer()
}

// ApplyDelta orders one depth event against the current state: duplicates are
// discarded, a bridging or contiguous range is applied, and any hole ahead of
// lastUpdateId+1 invalidates the book until a fresh snapshot recovers it.
func (b *Book) ApplyDelta(d Delta, receivedAtMS int64) error {
	if err := validateSide(d.Bids, "bids"); err != nil {
		return err
	}
	if err := validateSide(d.Asks, "asks"); err != nil {
		return err
	}
	if d.StartSeq > d.EndSeq {
		return fmt.Errorf("book: delta start %d exceeds end %d", d.StartSeq, d.EndSeq)
	}
	if b.invalidCause != "" {
		return nil
	}
	if !b.ready {
		return b.bufferDelta(d, receivedAtMS)
	}
	switch {
	case d.EndSeq <= b.lastUpdateID:
		return nil
	case d.StartSeq <= b.lastUpdateID+1:
		b.applyDelta(d, receivedAtMS)
		return nil
	default:
		return b.invalidate(causeGap)
	}
}

// Interrupt marks the stream broken (disconnect or queue overflow). Only a
// new snapshot restores readiness, mirroring a reconnect cycle.
func (b *Book) Interrupt(cause string, receivedAtMS int64) error {
	if cause == "" {
		cause = causeInterrupt
	}
	return b.invalidate(cause)
}

func (b *Book) invalidate(cause string) error {
	b.ready = false
	b.invalidCause = cause
	b.buffer = nil
	b.bookVersion++
	return nil
}

func (b *Book) bufferDelta(d Delta, receivedAtMS int64) error {
	if !b.snapshotted {
		b.buffer = append(b.buffer, bufferedDelta{delta: d, at: receivedAtMS})
		if len(b.buffer) > b.cfg.BufferLimit {
			return b.invalidate(causeOverflow)
		}
		return nil
	}
	switch {
	case d.EndSeq <= b.lastUpdateID:
		return nil
	case d.StartSeq > b.lastUpdateID+1:
		return b.invalidate(causeStaleSnapshot)
	default:
		b.applyDelta(d, receivedAtMS)
		return b.drainBuffer()
	}
}

func (b *Book) drainBuffer() error {
	for len(b.buffer) > 0 {
		bd := b.buffer[0]
		b.buffer = b.buffer[1:]
		if bd.delta.StartSeq > b.lastUpdateID+1 {
			return b.invalidate(causeStaleSnapshot)
		}
		b.applyDelta(bd.delta, bd.at)
	}
	return nil
}

func trimBuffered(buffer []bufferedDelta, lastUpdateID uint64) []bufferedDelta {
	kept := buffer[:0]
	for _, bd := range buffer {
		if bd.delta.EndSeq > lastUpdateID {
			kept = append(kept, bd)
		}
	}
	return kept
}

func (b *Book) applyDelta(d Delta, receivedAtMS int64) {
	applySide(b.sides["bids"], d.Bids)
	applySide(b.sides["asks"], d.Asks)
	b.lastUpdateID = d.EndSeq
	b.lastEventMS = d.EventTimeMS
	b.lastReceived = receivedAtMS
	b.bookVersion++
	b.ready = true
}

func applySide(side map[string]string, levels []Level) {
	for _, l := range levels {
		if isZero(l.Quantity) {
			delete(side, l.Price)
			continue
		}
		side[l.Price] = l.Quantity
	}
}

func sideMap(levels []Level) map[string]string {
	m := make(map[string]string, len(levels))
	for _, l := range levels {
		m[l.Price] = l.Quantity
	}
	return m
}

func validateSide(levels []Level, side string) error {
	for _, l := range levels {
		if err := validateLevel(l, side); err != nil {
			return err
		}
	}
	return nil
}

// Readiness reports whether calculations may consume the book at nowMS.
// It returns the blocking reason otherwise, using the withdraw vocabulary.
func (b *Book) Readiness(nowMS int64) (bool, string) {
	switch {
	case b.invalidCause != "":
		return false, ReasonInvalidBook
	case !b.ready:
		return false, ReasonSyncing
	case b.lastEventMS > 0 && nowMS-b.lastEventMS > b.cfg.MaxAgeMS:
		return false, ReasonStaleBook
	default:
		return true, ""
	}
}

// State emits the normalized book.state.v1 payload for the current state.
// An invalid book carries only its reason; sides are dropped.
func (b *Book) State() State {
	st := State{
		Type:           "book.state.v1",
		Mode:           b.cfg.Mode,
		Venue:          b.cfg.Venue,
		Instrument:     b.cfg.Instrument,
		BaseAssetID:    b.cfg.BaseAssetID,
		QuoteAssetID:   b.cfg.QuoteAssetID,
		CatalogVersion: b.cfg.CatalogVersion,
		Epoch:          b.cfg.Epoch,
		BookVersion:    b.bookVersion,
		ReceivedAtMS:   b.lastReceived,
	}
	if st.BookVersion < 1 {
		st.BookVersion = 0
	}
	if st.BookVersion < 1 {
		st.BookVersion = 0
	}
	if b.ready && b.invalidCause == "" && len(b.sides["bids"]) > 0 && len(b.sides["asks"]) > 0 {
		st.Quality = QualityReady
		st.SourceSequence = map[string]string{b.cfg.SequenceKey: fmt.Sprintf("%d", b.lastUpdateID)}
		st.SourceTimeMS = b.lastEventMS
		st.Bids = sortedLevels(b.sides["bids"], true)
		st.Asks = sortedLevels(b.sides["asks"], false)
		return st
	}
	st.Quality = QualityInvalid
	st.Reason = b.readyReason()
	return st
}

func (b *Book) readyReason() string {
	if b.invalidCause != "" {
		return b.invalidCause
	}
	if len(b.sides["bids"]) == 0 || len(b.sides["asks"]) == 0 {
		return "empty_side"
	}
	return ReasonSyncing
}

// State is the JSON shape of the versioned book state contract.
type State struct {
	Type           string            `json:"type"`
	Mode           string            `json:"mode"`
	Venue          string            `json:"venue"`
	Instrument     string            `json:"instrument"`
	BaseAssetID    string            `json:"base_asset_id"`
	QuoteAssetID   string            `json:"quote_asset_id"`
	CatalogVersion int64             `json:"catalog_version"`
	Epoch          string            `json:"epoch"`
	BookVersion    int64             `json:"book_version"`
	SourceSequence map[string]string `json:"source_sequence,omitempty"`
	SourceTimeMS   int64             `json:"source_time_ms"`
	ReceivedAtMS   int64             `json:"received_at_ms"`
	Quality        string            `json:"quality"`
	Bids           []Level           `json:"bids"`
	Asks           []Level           `json:"asks"`
	Reason         string            `json:"reason,omitempty"`
}

func sortedLevels(side map[string]string, descending bool) []Level {
	prices := make([]string, 0, len(side))
	for p := range side {
		prices = append(prices, p)
	}
	sort.Slice(prices, func(i, j int) bool {
		c := compareDec(prices[i], prices[j])
		if descending {
			return c > 0
		}
		return c < 0
	})
	out := make([]Level, 0, len(prices))
	for _, p := range prices {
		out = append(out, Level{Price: p, Quantity: side[p]})
	}
	return out
}
