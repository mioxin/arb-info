// Package l2 is the shared order-book core of the venues whose channels
// send absolute level sizes: a snapshot replaces both sides, an update sets
// each level to its size and a zero size deletes it. The venue packages
// (Bybit, OKX, Bitget) decode their wire frames and decide, from their own
// sequence-link rules, whether a frame is applied, ignored or breaks the
// book; this package owns the sides, the clocks, the connection epoch and
// the book.state.v1 emission, so those rules exist once.
//
// A Book is single-goroutine by design: the market loop owns it.
package l2

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/mioxin/arb-info/internal/book"
)

// MaxCounter is the largest integer the v1 contracts allow on the wire.
const MaxCounter = int64(9007199254740991)

// Invalidation causes reported as the book.state.v1 reason.
const (
	CauseGap       = "gap"
	CauseReset     = "sequence_reset"
	CauseInterrupt = "interrupt"
)

// wirePattern is the exact decimal form shared by the v1 contracts: no
// leading zeros, optional fraction, no exponent.
var wirePattern = regexp.MustCompile(`^(0|[1-9][0-9]*)([.][0-9]+)?$`)

// Config identifies the stream and sets the freshness limit.
type Config struct {
	Mode           string `json:"mode"`
	Venue          string `json:"venue"`
	Symbol         string `json:"symbol"` // the venue's wire symbol
	Instrument     string `json:"instrument"`
	BaseAssetID    string `json:"base_asset_id"`
	QuoteAssetID   string `json:"quote_asset_id"`
	CatalogVersion int64  `json:"catalog_version"`
	Epoch          string `json:"epoch"`
	MaxAgeMS       int64  `json:"max_age_ms"`
}

// Book is the applied state of one stream inside one connection epoch.
type Book struct {
	cfg            Config
	snapshotted    bool
	invalidCause   string
	bookVersion    int64
	lastEventMS    int64
	lastReceivedMS int64
	requireEpoch   bool
	retiredEpochs  map[string]struct{}
	bids, asks     map[string]book.Level
}

// New returns a Book awaiting its first snapshot. mode defaults to
// synthetic; venue must be set.
func New(cfg Config) *Book {
	if cfg.Mode == "" {
		cfg.Mode = "synthetic"
	}
	return &Book{
		cfg:           cfg,
		retiredEpochs: map[string]struct{}{},
		bids:          map[string]book.Level{},
		asks:          map[string]book.Level{},
	}
}

// Config reports the stream identity, including the current epoch.
func (b *Book) Config() Config { return b.cfg }

// Live reports a snapshotted book that no break has invalidated since.
func (b *Book) Live() bool { return b.snapshotted && b.invalidCause == "" }

// Version is the current book_version, cheaper than building a State.
func (b *Book) Version() int64 { return b.bookVersion }

// Epoch is the current connection generation.
func (b *Book) Epoch() string { return b.cfg.Epoch }

// LastEventMS is the venue time of the newest applied frame.
func (b *Book) LastEventMS() int64 { return b.lastEventMS }

// LastReceivedMS reports the capture time attached to the current state.
func (b *Book) LastReceivedMS() int64 { return b.lastReceivedMS }

// Snapshotted reports whether any snapshot was installed in this epoch.
func (b *Book) Snapshotted() bool { return b.snapshotted }

// InvalidCause reports the outstanding interruption, if any.
func (b *Book) InvalidCause() string { return b.invalidCause }

// Superseded reports whether a snapshot at eventMS is not newer than the
// book: older by venue time, or of the same time and not newer by the
// venue's sequence. Installing it would show older levels under the
// book's newer freshness time.
func (b *Book) Superseded(eventMS int64, seqNotNewer bool) bool {
	return eventMS < b.lastEventMS || (eventMS == b.lastEventMS && seqNotNewer)
}

// Levels converts wire [price, size, ...] entries to levels. width is the
// venue's entry length; only price and size are kept. A snapshot requires
// positive sizes.
func Levels(entries [][]string, side string, width int, snapshot bool) ([]book.Level, error) {
	return levels(entries, side, width, snapshot, make(map[string]bool, len(entries)))
}

// OrderedLevels preserves repeated price updates in wire order for venues
// where the final entry at a price takes effect.
func OrderedLevels(entries [][]string, side string, width int, snapshot bool) ([]book.Level, error) {
	return levels(entries, side, width, snapshot, nil)
}

func levels(entries [][]string, side string, width int, snapshot bool, seen map[string]bool) ([]book.Level, error) {
	out := make([]book.Level, 0, len(entries))
	for _, e := range entries {
		if len(e) != width {
			return nil, fmt.Errorf("malformed %s entry %v: want %d fields", side, e, width)
		}
		if !wirePattern.MatchString(e[0]) || !wirePattern.MatchString(e[1]) {
			return nil, fmt.Errorf("malformed %s level %q/%q", side, e[0], e[1])
		}
		if isZero(e[0]) {
			return nil, fmt.Errorf("%s price must be positive, got %q", side, e[0])
		}
		if snapshot && isZero(e[1]) {
			return nil, fmt.Errorf("%s snapshot size must be positive, got %q", side, e[1])
		}
		if seen != nil {
			key := canonicalPrice(e[0])
			if seen[key] {
				return nil, fmt.Errorf("%s repeats price %q in one frame", side, e[0])
			}
			seen[key] = true
		}
		out = append(out, book.Level{Price: e[0], Quantity: e[1]})
	}
	return out, nil
}

// CheckClock rejects a frame whose venue time is missing, out of the
// counter range or later than its capture time.
func CheckClock(eventMS, receivedMS int64) error {
	switch {
	case receivedMS < 0 || receivedMS > MaxCounter:
		return fmt.Errorf("received_at_ms %d outside counter range", receivedMS)
	case eventMS <= 0 || eventMS > MaxCounter:
		return fmt.Errorf("event time %d missing or outside counter range", eventMS)
	case eventMS > receivedMS:
		return fmt.Errorf("event time %d is in the future of capture time %d", eventMS, receivedMS)
	}
	return nil
}

// Replace installs a snapshot: both sides, the clocks, and a live book.
func (b *Book) Replace(bids, asks []book.Level, eventMS, receivedMS int64) {
	b.ReplaceAt(bids, asks, max(b.lastEventMS, eventMS), max(b.lastReceivedMS, receivedMS))
}

// ReplaceAt records the supplied clocks exactly. Bybit needs it: its
// checkpoints keep a delayed capture time instead of the latest one.
func (b *Book) ReplaceAt(bids, asks []book.Level, eventMS, receivedMS int64) {
	b.bids, b.asks = sideMap(bids), sideMap(asks)
	b.snapshotted = true
	b.invalidCause = ""
	b.lastEventMS, b.lastReceivedMS = eventMS, receivedMS
	b.bookVersion++
}

// Update applies absolute sizes; a zero size deletes the level.
func (b *Book) Update(bids, asks []book.Level, eventMS, receivedMS int64) {
	b.UpdateAt(bids, asks, max(b.lastEventMS, eventMS), max(b.lastReceivedMS, receivedMS))
}

// UpdateAt records the supplied clocks exactly, for Bybit like ReplaceAt.
func (b *Book) UpdateAt(bids, asks []book.Level, eventMS, receivedMS int64) {
	applySide(b.bids, bids)
	applySide(b.asks, asks)
	b.lastEventMS, b.lastReceivedMS = eventMS, receivedMS
	b.bookVersion++
}

// ObserveReceived advances capture time without changing the version.
func (b *Book) ObserveReceived(receivedMS int64) {
	if receivedMS >= 0 && receivedMS <= MaxCounter {
		b.lastReceivedMS = max(b.lastReceivedMS, receivedMS)
	}
}

// InvalidateAt records the cause and capture time even when the book is
// already invalid. Bybit needs it: each of its interruptions is a new version.
func (b *Book) InvalidateAt(cause string, receivedMS int64) {
	b.invalidCause = cause
	b.lastReceivedMS = receivedMS
	b.bookVersion++
}

// Invalidate blocks the book with cause until the next snapshot. A book
// already invalid keeps its first cause and version: a later break adds no
// information.
func (b *Book) Invalidate(cause string, receivedMS int64) {
	b.ObserveReceived(receivedMS)
	if b.invalidCause != "" {
		return
	}
	b.InvalidateAt(cause, b.lastReceivedMS)
}

// Interrupt records a capture loss (disconnect or queue overflow): the
// book stays invalid until the next snapshot.
func (b *Book) Interrupt(cause string, receivedMS int64) error {
	if receivedMS < 0 || receivedMS > MaxCounter {
		return fmt.Errorf("received_at_ms %d outside counter range", receivedMS)
	}
	if cause == "" {
		cause = CauseInterrupt
	}
	b.Invalidate(cause, receivedMS)
	return nil
}

// NewEpoch retires the current connection generation: the book empties,
// stays syncing until a snapshot of the new epoch, and every later frame
// must name its epoch.
func (b *Book) NewEpoch(epoch string, receivedMS int64) error {
	return b.NewEpochWithCause(epoch, receivedMS, "")
}

// NewEpochWithCause switches generation with the adapter's initial invalidation cause.
func (b *Book) NewEpochWithCause(epoch string, receivedMS int64, cause string) error {
	switch {
	case receivedMS < 0 || receivedMS > MaxCounter:
		return fmt.Errorf("received_at_ms %d outside counter range", receivedMS)
	case epoch == "":
		return fmt.Errorf("new epoch id is required")
	case epoch == b.cfg.Epoch:
		return fmt.Errorf("epoch %q is already current", epoch)
	}
	if _, retired := b.retiredEpochs[epoch]; retired {
		return fmt.Errorf("epoch %q was already retired", epoch)
	}
	b.retiredEpochs[b.cfg.Epoch] = struct{}{}
	b.cfg.Epoch = epoch
	b.requireEpoch = true
	b.snapshotted = false
	b.invalidCause = cause
	b.lastEventMS = 0
	b.lastReceivedMS = receivedMS
	b.bids, b.asks = map[string]book.Level{}, map[string]book.Level{}
	b.bookVersion++
	return nil
}

// Owned checks a frame's epoch label against the current generation. A
// frame of a retired epoch is a stale straggler: skip it. Any other
// mismatch is an error, and the caller invalidates on an update.
func (b *Book) Owned(epoch string) (skip bool, err error) {
	if epoch == "" {
		if b.requireEpoch {
			return false, fmt.Errorf("event epoch is required after an epoch switch")
		}
		return false, nil
	}
	if epoch == b.cfg.Epoch {
		return false, nil
	}
	if _, retired := b.retiredEpochs[epoch]; retired {
		return true, nil
	}
	return false, fmt.Errorf("event epoch %q does not match current epoch %q", epoch, b.cfg.Epoch)
}

// Eligible reports a live book with both sides and a venue clock: the
// structural part of readiness, and the checkpoint quality.
func (b *Book) Eligible() bool {
	return b.Live() && len(b.bids) > 0 && len(b.asks) > 0 && b.lastEventMS > 0
}

// Readiness reports whether calculations may consume the book at nowMS,
// with the inclusive freshness boundary shared by every venue.
func (b *Book) Readiness(nowMS int64) (bool, string) {
	switch {
	case b.invalidCause != "":
		return false, book.ReasonInvalidBook
	case !b.snapshotted:
		return false, book.ReasonSyncing
	case len(b.bids) == 0 || len(b.asks) == 0:
		return false, book.ReasonEmptySide
	case nowMS < b.lastEventMS:
		return false, book.ReasonFutureClock
	case nowMS-b.lastEventMS > b.cfg.MaxAgeMS:
		return false, book.ReasonStaleBook
	default:
		return true, ""
	}
}

// State emits book.state.v1 with the venue's source sequence. Invalidation
// keeps the latest source metadata; levels are emitted only when eligible.
func (b *Book) State(sequence map[string]string) book.State {
	if sequence == nil {
		sequence = map[string]string{}
	}
	st := book.State{
		Type:           "book.state.v1",
		Mode:           b.cfg.Mode,
		Venue:          b.cfg.Venue,
		Instrument:     b.cfg.Instrument,
		BaseAssetID:    b.cfg.BaseAssetID,
		QuoteAssetID:   b.cfg.QuoteAssetID,
		CatalogVersion: b.cfg.CatalogVersion,
		Epoch:          b.cfg.Epoch,
		BookVersion:    b.bookVersion,
		SourceSequence: sequence,
		ReceivedAtMS:   b.lastReceivedMS,
		Bids:           []book.Level{},
		Asks:           []book.Level{},
	}
	if b.lastEventMS > 0 {
		t := b.lastEventMS
		st.SourceTimeMS = &t
	}
	if b.Eligible() {
		st.Quality = book.QualityReady
		st.Bids = sortedLevels(b.bids, true)
		st.Asks = sortedLevels(b.asks, false)
		return st
	}
	st.Quality = book.QualityInvalid
	switch {
	case b.invalidCause != "":
		st.Reason = b.invalidCause
	case !b.snapshotted:
		st.Reason = book.ReasonSyncing
	default:
		st.Reason = book.ReasonEmptySide
	}
	return st
}

// Saved is the complete core state; venue packages embed it in theirs.
type Saved struct {
	Config         Config       `json:"config"`
	Snapshotted    bool         `json:"snapshotted"`
	InvalidCause   string       `json:"invalid_cause,omitempty"`
	BookVersion    int64        `json:"book_version"`
	LastEventMS    int64        `json:"last_event_ms"`
	LastReceivedMS int64        `json:"last_received_ms"`
	RequireEpoch   bool         `json:"require_epoch"`
	RetiredEpochs  []string     `json:"retired_epochs"`
	Bids           []book.Level `json:"bids"`
	Asks           []book.Level `json:"asks"`
}

// Save returns a deep copy; equal books save to equal JSON.
func (b *Book) Save() Saved {
	retired := slices.Sorted(maps.Keys(b.retiredEpochs))
	if retired == nil {
		retired = []string{}
	}
	return Saved{
		Config: b.cfg, Snapshotted: b.snapshotted, InvalidCause: b.invalidCause,
		BookVersion: b.bookVersion, LastEventMS: b.lastEventMS, LastReceivedMS: b.lastReceivedMS,
		RequireEpoch: b.requireEpoch, RetiredEpochs: retired,
		Bids: sortedLevels(b.bids, true), Asks: sortedLevels(b.asks, false),
	}
}

// Restore rebuilds a Book, validating what the live path validates, so a
// damaged checkpoint fails instead of producing a plausible wrong book.
func Restore(s Saved) (*Book, error) {
	b := New(s.Config)
	if b.cfg != s.Config || s.Config.Venue == "" {
		return nil, fmt.Errorf("saved config is missing defaults")
	}
	for name, v := range map[string]int64{
		"book_version": s.BookVersion, "last_event_ms": s.LastEventMS, "last_received_ms": s.LastReceivedMS,
	} {
		if v < 0 || v > MaxCounter {
			return nil, fmt.Errorf("saved %s %d outside counter range", name, v)
		}
	}
	for _, side := range []struct {
		name   string
		levels []book.Level
	}{{"bids", s.Bids}, {"asks", s.Asks}} {
		entries := make([][]string, len(side.levels))
		for i, l := range side.levels {
			entries[i] = []string{l.Price, l.Quantity}
		}
		if _, err := Levels(entries, side.name, 2, true); err != nil {
			return nil, fmt.Errorf("saved %w", err)
		}
	}
	if !s.Snapshotted && len(s.Bids)+len(s.Asks) > 0 {
		return nil, fmt.Errorf("saved book has levels but no snapshot")
	}
	if slices.Contains(s.RetiredEpochs, s.Config.Epoch) {
		return nil, fmt.Errorf("saved current epoch %q is retired", s.Config.Epoch)
	}
	b.snapshotted, b.invalidCause = s.Snapshotted, s.InvalidCause
	b.bookVersion, b.lastEventMS, b.lastReceivedMS = s.BookVersion, s.LastEventMS, s.LastReceivedMS
	b.requireEpoch = s.RequireEpoch
	for _, epoch := range s.RetiredEpochs {
		b.retiredEpochs[epoch] = struct{}{}
	}
	b.bids, b.asks = sideMap(s.Bids), sideMap(s.Asks)
	return b, nil
}

func sideMap(levels []book.Level) map[string]book.Level {
	m := make(map[string]book.Level, len(levels))
	for _, l := range levels {
		m[canonicalPrice(l.Price)] = l
	}
	return m
}

func applySide(side map[string]book.Level, levels []book.Level) {
	for _, l := range levels {
		key := canonicalPrice(l.Price)
		if isZero(l.Quantity) {
			delete(side, key)
			continue
		}
		side[key] = l
	}
}

// canonicalPrice reduces equivalent decimal spellings ("90.00", "90.0",
// "90") to one map key.
func canonicalPrice(s string) string {
	whole, frac, _ := strings.Cut(s, ".")
	frac = strings.TrimRight(frac, "0")
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}

func isZero(s string) bool {
	return strings.Trim(strings.Replace(s, ".", "", 1), "0") == ""
}

// compareDec orders two canonical prices (canonicalPrice of a wire
// decimal: no leading zeros, no trailing fractional zeros) numerically
// without allocating. With equal whole parts, the fractions compare as
// plain strings: neither can be a zero-padded spelling of the other.
func compareDec(a, b string) int {
	aw, af, _ := strings.Cut(a, ".")
	bw, bf, _ := strings.Cut(b, ".")
	if len(aw) != len(bw) {
		return len(aw) - len(bw)
	}
	if c := strings.Compare(aw, bw); c != 0 {
		return c
	}
	return strings.Compare(af, bf)
}

func sortedLevels(side map[string]book.Level, descending bool) []book.Level {
	keys := slices.Collect(maps.Keys(side))
	sort.Slice(keys, func(i, j int) bool {
		c := compareDec(keys[i], keys[j])
		if descending {
			return c > 0
		}
		return c < 0
	})
	out := make([]book.Level, 0, len(keys))
	for _, k := range keys {
		out = append(out, side[k])
	}
	return out
}
