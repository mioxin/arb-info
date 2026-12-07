package book

import (
	"fmt"
	"math"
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
	ReasonEmptySide    = "empty_side"
	causeGap           = "gap"
	causeOverflow      = "queue_overflow"
	causeStaleSnapshot = "stale_snapshot"
	causeInterrupt     = "interrupt"
)

// maxCounter is the largest integer the v1 contracts allow on the wire.
const maxCounter = int64(9007199254740991)

// Config identifies the stream and sets the freshness and buffering limits.
// The sequence keys are the venue's native field names recorded in
// source_sequence: Binance uses "lastUpdateId" for a snapshot and "u" for
// an applied delta.
type Config struct {
	Mode           string `json:"mode"`
	Venue          string `json:"venue"`
	Instrument     string `json:"instrument"`
	BaseAssetID    string `json:"base_asset_id"`
	QuoteAssetID   string `json:"quote_asset_id"`
	CatalogVersion int64  `json:"catalog_version"`
	Epoch          string `json:"epoch"`
	SnapshotSeqKey string `json:"snapshot_seq_key"`
	DeltaSeqKey    string `json:"delta_seq_key"`
	MaxAgeMS       int64  `json:"max_age_ms"`
	BufferLimit    int    `json:"buffer_limit"`
}

// Snapshot is a full replacement of both sides, carrying the venue's
// lastUpdateId that deltas must bridge from.
type Snapshot struct {
	Epoch        string
	LastUpdateID uint64
	EventTimeMS  int64
	Bids         []Level
	Asks         []Level
}

// Delta is one depth-difference event covering sequence range [StartSeq, EndSeq].
type Delta struct {
	Epoch       string
	StartSeq    uint64
	EndSeq      uint64
	EventTimeMS int64
	Bids        []Level
	Asks        []Level
}

// Book holds the applied state of one venue stream inside one connection
// epoch. All methods are single-goroutine by design: the ingest loop owns
// the Book and serializes access, keeping the recovery rules deterministic.
type Book struct {
	cfg            Config
	snapshotted    bool
	ready          bool
	invalidCause   string
	lastUpdateID   uint64
	lastSeqKey     string
	bookVersion    int64
	lastEventMS    int64
	lastReceivedMS int64
	sides          map[string]map[string]Level
	retiredEpochs  map[string]bool
	epochSwitched  bool
	buffer         []bufferedDelta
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
	if cfg.SnapshotSeqKey == "" {
		cfg.SnapshotSeqKey = "lastUpdateId"
	}
	if cfg.DeltaSeqKey == "" {
		cfg.DeltaSeqKey = "u"
	}
	return &Book{
		cfg:           cfg,
		sides:         map[string]map[string]Level{"bids": {}, "asks": {}},
		retiredEpochs: map[string]bool{},
		bookVersion:   1,
	}
}

// ApplySnapshot replaces both sides and drains buffered deltas that the
// snapshot already covers, bridging from lastUpdateId+1 inside [U,u]. A
// delta that arrived while a previous book was invalid counts as the new
// generation and participates in the bridge like any buffered event.
func (b *Book) ApplySnapshot(s Snapshot, receivedAtMS int64) error {
	if s.Epoch != "" && s.Epoch != b.cfg.Epoch {
		return nil
	}
	if err := b.requireOwnership(s.Epoch); err != nil {
		return err
	}
	if err := validateSide(s.Bids, "bids", true); err != nil {
		return err
	}
	if err := validateSide(s.Asks, "asks", true); err != nil {
		return err
	}
	if err := validateClock(s.EventTimeMS, receivedAtMS, true); err != nil {
		return err
	}
	b.sides["bids"] = sideMap(s.Bids)
	b.sides["asks"] = sideMap(s.Asks)
	b.lastUpdateID = s.LastUpdateID
	b.lastSeqKey = b.cfg.SnapshotSeqKey
	b.lastEventMS = s.EventTimeMS
	b.lastReceivedMS = receivedAtMS
	b.bookVersion++
	b.ready = false
	b.invalidCause = ""
	b.snapshotted = true
	return b.drainBuffer()
}

// ApplyDelta orders one depth event against the current state: duplicates
// are discarded, a bridging or contiguous range is applied, and any hole
// ahead of lastUpdateId+1 invalidates the book. While no snapshot is in
// force (before the first snapshot or after an invalidation) the event is
// buffered for the next snapshot instead.
func (b *Book) ApplyDelta(d Delta, receivedAtMS int64) error {
	if d.Epoch != "" && d.Epoch != b.cfg.Epoch {
		return nil
	}
	if err := b.requireOwnership(d.Epoch); err != nil {
		return err
	}
	if err := validateSide(d.Bids, "bids", false); err != nil {
		return err
	}
	if err := validateSide(d.Asks, "asks", false); err != nil {
		return err
	}
	if err := validateClock(d.EventTimeMS, receivedAtMS, false); err != nil {
		return err
	}
	if d.StartSeq > d.EndSeq {
		return fmt.Errorf("book: delta start %d exceeds end %d", d.StartSeq, d.EndSeq)
	}
	if b.invalidCause != "" || !b.snapshotted {
		b.buffer = append(b.buffer, bufferedDelta{delta: d, at: receivedAtMS})
		if len(b.buffer) > b.cfg.BufferLimit {
			return b.invalidate(causeOverflow)
		}
		return nil
	}
	if err := b.disposition(d, receivedAtMS); err != nil {
		return err
	}
	return b.drainBuffer()
}

// Interrupt marks the stream broken (disconnect or queue overflow). A
// disconnect labeled with a superseded generation is a stale straggler and
// is ignored; it cannot invalidate the current book. Events keep buffering
// for the replacement snapshot, which alone restores readiness.
func (b *Book) Interrupt(epoch, cause string) error {
	if epoch != "" && epoch != b.cfg.Epoch {
		return nil
	}
	if err := b.requireOwnership(epoch); err != nil {
		return err
	}
	if cause == "" {
		cause = causeInterrupt
	}
	return b.invalidate(cause)
}

// NewEpoch switches the connection generation after a reconnect: the old
// generation's buffered events and source metadata are dropped, and the
// book stays invalid until the new stream's snapshot bridges.
func (b *Book) NewEpoch(epoch string) error {
	if epoch == "" || epoch == b.cfg.Epoch || b.retiredEpochs[epoch] {
		return fmt.Errorf("book: epoch %q is not a new generation", epoch)
	}
	b.retiredEpochs[b.cfg.Epoch] = true
	b.epochSwitched = true
	b.cfg.Epoch = epoch
	b.sides["bids"] = map[string]Level{}
	b.sides["asks"] = map[string]Level{}
	b.lastUpdateID = 0
	b.lastSeqKey = ""
	b.lastEventMS = 0
	b.lastReceivedMS = 0
	return b.invalidate("epoch_change")
}

// requireOwnership rejects unlabeled deliveries once the stream has used
// more than one generation: in a mixed journal an unlabeled event has no
// provable owner, so it is an error rather than a guess.
func (b *Book) requireOwnership(epoch string) error {
	if b.epochSwitched && epoch == "" {
		return fmt.Errorf("book: unlabeled delivery after an epoch switch")
	}
	return nil
}

func (b *Book) invalidate(cause string) error {
	b.ready = false
	b.snapshotted = false
	b.invalidCause = cause
	b.buffer = nil
	b.bookVersion++
	return nil
}

// nextSeq returns lastUpdateID+1 without wrapping at the sequence ceiling.
func nextSeq(last uint64) (uint64, bool) {
	if last == math.MaxUint64 {
		return 0, false
	}
	return last + 1, true
}

// drainBuffer applies buffered events end-first: a range the current ID
// already covers is a duplicate and is dropped, a bridgeable range is
// applied, and a hole past the current ID reports a gap once a bridge
// exists or a stale snapshot before one does.
func (b *Book) drainBuffer() error {
	for len(b.buffer) > 0 {
		bd := b.buffer[0]
		b.buffer = b.buffer[1:]
		if err := b.disposition(bd.delta, bd.at); err != nil {
			return err
		}
	}
	return nil
}

// disposition orders one delta against the current ID: a covered range is
// a duplicate and is dropped, a bridgeable range is applied, and a hole
// reports a gap once a bridge exists or a stale snapshot before one does.
func (b *Book) disposition(d Delta, receivedAtMS int64) error {
	if d.EndSeq <= b.lastUpdateID {
		return nil
	}
	next, ok := nextSeq(b.lastUpdateID)
	if !ok || d.StartSeq > next {
		if b.ready {
			return b.invalidate(causeGap)
		}
		return b.invalidate(causeStaleSnapshot)
	}
	b.applyDelta(d, receivedAtMS)
	return nil
}

func (b *Book) applyDelta(d Delta, receivedAtMS int64) {
	applySide(b.sides["bids"], d.Bids)
	applySide(b.sides["asks"], d.Asks)
	b.lastUpdateID = d.EndSeq
	b.lastSeqKey = b.cfg.DeltaSeqKey
	b.lastEventMS = d.EventTimeMS
	b.lastReceivedMS = receivedAtMS
	b.bookVersion++
	b.ready = true
}

func applySide(side map[string]Level, levels []Level) {
	for _, l := range levels {
		key := canonicalPrice(l.Price)
		if isZero(l.Quantity) {
			delete(side, key)
			continue
		}
		side[key] = Level{Price: l.Price, Quantity: l.Quantity}
	}
}

func sideMap(levels []Level) map[string]Level {
	m := make(map[string]Level, len(levels))
	for _, l := range levels {
		m[canonicalPrice(l.Price)] = l
	}
	return m
}

// validateClock enforces the contract's counter bounds and future-event
// policy: an event time above the recorder's capture time is rejected, and
// deltas must always carry a positive exchange timestamp.
func validateClock(eventTimeMS, receivedAtMS int64, snapshot bool) error {
	if receivedAtMS < 0 || receivedAtMS > maxCounter {
		return fmt.Errorf("book: received_at_ms %d outside counter range", receivedAtMS)
	}
	if eventTimeMS < 0 || eventTimeMS > maxCounter {
		return fmt.Errorf("book: event time %d outside counter range", eventTimeMS)
	}
	if eventTimeMS > receivedAtMS {
		return fmt.Errorf("book: event time %d is in the future of capture time %d", eventTimeMS, receivedAtMS)
	}
	if !snapshot && eventTimeMS == 0 {
		return fmt.Errorf("book: delta event time is missing")
	}
	return nil
}
