// Package bybit maintains a normalized limit-order-book state from the
// Bybit v5 spot public orderbook.50 channel, following the recovery rules
// recorded in catalog.yaml: both sides are replaced on a snapshot, deltas
// carry absolute sizes with a zero size deleting the level, and a disconnect
// or capture loss invalidates the book until the next snapshot. The u/seq
// sequence numbers are recorded but never assumed contiguous. The live dial
// stays gated on the permissions matrix (catalog mode synthetic_only, no
// approved venue); this package replays recorded, wire-shaped fixtures only.
//
// Like the Binance core in internal/book, all methods are single-goroutine
// by design: the ingest loop owns the Book and serializes access. The wire
// validators are deliberately self-contained, mirroring the independence
// discipline of internal/pricing: each package owns its decimal parsing.
package bybit

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/mioxin/arb-info/internal/book"
)

// maxCounter is the largest integer the v1 contracts allow on the wire.
const maxCounter = int64(9007199254740991)

// Config identifies the stream and sets the freshness limit.
type Config struct {
	Mode           string `json:"mode"`
	Venue          string `json:"venue"`
	Symbol         string `json:"symbol"` // wire symbol, e.g. BTCUSDT
	Instrument     string `json:"instrument"`
	BaseAssetID    string `json:"base_asset_id"`
	QuoteAssetID   string `json:"quote_asset_id"`
	CatalogVersion int64  `json:"catalog_version"`
	Epoch          string `json:"epoch"`
	MaxAgeMS       int64  `json:"max_age_ms"`
}

// Book holds the applied state of one Bybit spot stream inside one capture
// epoch. Frames before the first snapshot, and any frame after an interrupt,
// are dropped: Bybit deltas are absolute, so a valid base requires a fresh
// snapshot, and the catalog forbids assuming cross-sequence contiguity.
type Book struct {
	cfg             Config
	snapshotted     bool
	invalidCause    string
	lastU           uint64
	lastSeq         uint64
	bookVersion     int64
	lastEventMS     int64
	lastReceivedMS  int64
	snapshotHistory []Frame
	invalidatedAtMS int64
	requireEpoch    bool
	retiredEpochs   map[string]struct{}
	bids            map[string]book.Level
	asks            map[string]book.Level
}

// New returns a Book in the syncing state, awaiting its first snapshot.
func New(cfg Config) *Book {
	if cfg.Venue == "" {
		cfg.Venue = "bybit"
	}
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

// Config reports the stream identity the Book was constructed with.
func (b *Book) Config() Config { return b.cfg }

// ApplySnapshot replaces both sides with the frame's levels and clears any
// invalidation. The topic must match the configured symbol.
func (b *Book) ApplySnapshot(f Frame, receivedAtMS int64) error {
	if err := b.validateFrame(f, receivedAtMS, true); err != nil {
		return err
	}
	bids, asks := map[string]book.Level{}, map[string]book.Level{}
	for _, l := range f.Data.B {
		bids[canonicalPrice(l[0])] = book.Level{Price: l[0], Quantity: l[1]}
	}
	for _, l := range f.Data.A {
		asks[canonicalPrice(l[0])] = book.Level{Price: l[0], Quantity: l[1]}
	}
	if err := validateSideMap(bids, "bids", true); err != nil {
		return err
	}
	if err := validateSideMap(asks, "asks", true); err != nil {
		return err
	}
	if b.invalidatedAtMS > 0 && f.CTS < b.invalidatedAtMS {
		b.snapshotHistory = append(b.snapshotHistory, f)
		return nil
	}
	if b.snapshotted && f.Data.Seq < b.lastSeq {
		b.snapshotHistory = append(b.snapshotHistory, f)
		return nil
	}
	if b.snapshotted && b.invalidCause == "" && f.CTS < b.lastEventMS {
		return nil
	}
	if b.snapshotted && b.invalidCause == "" &&
		(f.Data.Seq < b.lastSeq ||
			(f.Data.Seq == b.lastSeq &&
				(f.Data.U < b.lastU ||
					(f.CTS == b.lastEventMS && f.Data.U == b.lastU)))) {
		return nil
	}
	if b.snapshotted && b.invalidCause == "" {
		for _, prior := range b.snapshotHistory {
			if reflect.DeepEqual(prior, f) {
				return nil
			}
		}
	}
	if b.invalidCause != "" && f.CTS <= b.invalidatedAtMS {
		b.snapshotHistory = append(b.snapshotHistory, f)
		return nil
	}
	b.bids, b.asks = bids, asks
	b.applySeq(f, receivedAtMS)
	b.snapshotted = true
	b.invalidCause = ""
	b.snapshotHistory = append(b.snapshotHistory, f)
	b.bookVersion++
	return nil
}

// ApplyDelta sets each frame level to its absolute size, deleting zero
// levels. Deltas received without a valid base are dropped by contract:
// recovery requires a new snapshot.
func (b *Book) ApplyDelta(f Frame, receivedAtMS int64) error {
	if err := b.validateFrame(f, receivedAtMS, false); err != nil {
		b.invalidate(book.ReasonInvalidBook, receivedAtMS)
		return err
	}
	if !b.snapshotted || b.invalidCause != "" {
		return nil
	}
	if b.invalidatedAtMS > 0 && f.CTS < b.invalidatedAtMS {
		return nil
	}
	if f.CTS < b.lastEventMS ||
		f.Data.Seq < b.lastSeq ||
		(f.Data.Seq == b.lastSeq && f.Data.U <= b.lastU) {
		return nil
	}
	for _, l := range f.Data.B {
		b.applyLevel(b.bids, l, "bids")
	}
	for _, l := range f.Data.A {
		b.applyLevel(b.asks, l, "asks")
	}
	b.applySeq(f, receivedAtMS)
	b.bookVersion++
	return nil
}

// Interrupt invalidates the book with the given cause. Deltas are dropped
// until the next snapshot.
func (b *Book) Interrupt(cause string, receivedAtMS int64) error {
	if err := validateCounter(receivedAtMS, "received_at_ms"); err != nil {
		return err
	}
	if cause == "" {
		cause = book.ReasonSyncing
	}
	if b.invalidatedAtMS > receivedAtMS {
		if receivedAtMS > b.lastReceivedMS {
			b.lastReceivedMS = receivedAtMS
		}
		return nil
	}
	b.invalidate(cause, receivedAtMS)
	return nil
}

func (b *Book) invalidate(cause string, receivedAtMS int64) {
	cutoff := receivedAtMS
	if cutoff < b.lastEventMS {
		cutoff = b.lastEventMS
	}
	if receivedAtMS < 0 || receivedAtMS > maxCounter {
		cutoff = b.lastEventMS
		if b.invalidatedAtMS < cutoff {
			b.invalidatedAtMS = cutoff
		}
		b.invalidCause = book.ReasonInvalidBook
		b.bookVersion++
		return
	}
	if b.invalidatedAtMS > cutoff {
		if receivedAtMS >= 0 && receivedAtMS <= maxCounter && receivedAtMS > b.lastReceivedMS {
			b.lastReceivedMS = receivedAtMS
		}
		b.invalidCause = book.ReasonInvalidBook
		b.bookVersion++
		return
	}
	b.invalidCause = cause
	b.lastReceivedMS = receivedAtMS
	b.invalidatedAtMS = cutoff
	b.bookVersion++
}

// NewEpoch retires the current epoch: the book stays invalid until a
// snapshot inside the new epoch arrives, and no old frame may re-enter.
func (b *Book) NewEpoch(epoch string, receivedAtMS int64) error {
	if err := validateCounter(receivedAtMS, "received_at_ms"); err != nil {
		return err
	}
	if epoch == "" {
		return fmt.Errorf("bybit: new epoch id is required")
	}
	if epoch == b.cfg.Epoch {
		return fmt.Errorf("bybit: epoch %q is already current", epoch)
	}
	if _, retired := b.retiredEpochs[epoch]; retired {
		return fmt.Errorf("bybit: epoch %q was already retired", epoch)
	}
	b.retiredEpochs[b.cfg.Epoch] = struct{}{}
	b.cfg.Epoch = epoch
	b.requireEpoch = true
	b.snapshotted = false
	b.invalidCause = book.ReasonSyncing
	b.invalidatedAtMS = 0
	b.lastReceivedMS = receivedAtMS
	b.lastU, b.lastSeq, b.lastEventMS = 0, 0, 0
	b.snapshotHistory = nil
	b.bids, b.asks = map[string]book.Level{}, map[string]book.Level{}
	b.bookVersion++
	return nil
}

// applySeq records the frame's native sequence and clocks. lastSeq never
// decreases inside an epoch, and a snapshot below it returns before the
// history comparison, so history frames below it can never match again:
// dropping them keeps the checkpoint bounded without changing a decision.
func (b *Book) applySeq(f Frame, receivedAtMS int64) {
	b.lastU = f.Data.U
	b.lastSeq = f.Data.Seq
	b.snapshotHistory = slices.DeleteFunc(b.snapshotHistory, func(prior Frame) bool { return prior.Data.Seq < b.lastSeq })
	b.lastEventMS = f.CTS
	b.lastReceivedMS = receivedAtMS
	if b.invalidatedAtMS > 0 && f.CTS > b.invalidatedAtMS {
		b.invalidatedAtMS = f.CTS
	}
}

// applyLevel sets one absolute-size level, deleting it on zero.
func (b *Book) applyLevel(side map[string]book.Level, l []string, name string) {
	price := canonicalPrice(l[0])
	if isZero(l[1]) {
		delete(side, price)
		return
	}
	side[price] = book.Level{Price: l[0], Quantity: l[1]}
}

// validateFrame checks the topic, the sequence counters and every level of
// a wire frame against the v1 decimal and clock rules.
func (b *Book) validateFrame(f Frame, receivedAtMS int64, snapshot bool) error {
	if f.Topic != "orderbook.50."+b.cfg.Symbol {
		return fmt.Errorf("bybit: frame topic %q does not match symbol %q", f.Topic, b.cfg.Symbol)
	}
	if f.Data.Symbol != b.cfg.Symbol {
		return fmt.Errorf("bybit: payload symbol %q does not match symbol %q", f.Data.Symbol, b.cfg.Symbol)
	}
	if err := validateCounter(receivedAtMS, "received_at_ms"); err != nil {
		return err
	}
	if err := validateCounter(f.TS, "ts"); err != nil {
		return err
	}
	if err := validateCounter(f.CTS, "cts"); err != nil {
		return err
	}
	if f.CTS > receivedAtMS {
		return fmt.Errorf("bybit: event time %d is in the future of capture time %d", f.CTS, receivedAtMS)
	}
	if f.CTS == 0 {
		return fmt.Errorf("bybit: frame cts is missing")
	}
	if !snapshot && f.CTS == 0 {
		return fmt.Errorf("bybit: delta cts is missing")
	}
	if f.Data.U == 0 || f.Data.Seq == 0 {
		return fmt.Errorf("bybit: frame native sequence is missing")
	}
	for _, l := range f.Data.B {
		if err := validateLevelPair(l, "bids", snapshot); err != nil {
			return err
		}
	}
	for _, l := range f.Data.A {
		if err := validateLevelPair(l, "asks", snapshot); err != nil {
			return err
		}
	}
	if snapshot && (len(f.Data.B) == 0 || len(f.Data.A) == 0) {
		return fmt.Errorf("bybit: snapshot must carry both sides")
	}
	return nil
}

// validateLevelPair checks one [price, size] wire pair.
func validateLevelPair(l []string, side string, positiveQuantity bool) error {
	if len(l) != 2 {
		return fmt.Errorf("bybit: malformed %s level pair %v", side, l)
	}
	if !wirePattern.MatchString(l[0]) || !wirePattern.MatchString(l[1]) {
		return fmt.Errorf("bybit: malformed %s level %q/%q", side, l[0], l[1])
	}
	if isZero(l[0]) {
		return fmt.Errorf("bybit: %s price must be positive, got %q", side, l[0])
	}
	if positiveQuantity && isZero(l[1]) {
		return fmt.Errorf("bybit: %s snapshot size must be positive, got %q", side, l[1])
	}
	return nil
}

// validateSideMap checks every level of a full side.
func validateSideMap(side map[string]book.Level, name string, positiveQuantity bool) error {
	for _, l := range side {
		if err := validateLevelPair([]string{l.Price, l.Quantity}, name, positiveQuantity); err != nil {
			return err
		}
	}
	return nil
}

func validateCounter(v int64, name string) error {
	if v < 0 || v > maxCounter {
		return fmt.Errorf("bybit: %s %d outside counter range", name, v)
	}
	return nil
}

// canonicalPrice reduces equivalent decimal spellings ("90.00", "90.0",
// "90") to one exact identity so updates and deletes cannot fork a level.
func canonicalPrice(s string) string {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		frac := strings.TrimRight(s[i+1:], "0")
		if frac == "" {
			return s[:i]
		}
		return s[:i+1] + frac
	}
	return s
}

// isZero reports whether a validated decimal string equals zero.
func isZero(s string) bool {
	intPart, frac := splitDec(s)
	return intPart == "0" && strings.Trim(frac, "0") == ""
}

// compareDec compares two validated non-negative decimal strings exactly:
// no float conversion, so price ordering keeps full wire precision.
func compareDec(a, b string) int {
	ai, af := splitDec(a)
	bi, bf := splitDec(b)
	if len(ai) != len(bi) {
		if len(ai) < len(bi) {
			return -1
		}
		return 1
	}
	if c := strings.Compare(ai, bi); c != 0 {
		return c
	}
	af, bf = pad(af, bf)
	return strings.Compare(af, bf)
}

func splitDec(s string) (string, string) {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return s, ""
}

func pad(a, b string) (string, string) {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	return a + strings.Repeat("0", n-len(a)), b + strings.Repeat("0", n-len(b))
}

// eligible is the structural rule shared by readiness and emission: a
// snapshotted book with both nonempty sides and a real exchange clock.
func (b *Book) eligible() bool {
	return b.invalidCause == "" && b.snapshotted && len(b.bids) > 0 && len(b.asks) > 0 && b.lastEventMS > 0
}

// Readiness reports whether calculations may consume the book at nowMS,
// using the inclusive freshness boundary shared with the Binance core:
// the book is fresh through exactly lastEventMS+MaxAgeMS.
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

// State emits the normalized book.state.v1 payload. Invalidation preserves
// the latest known source metadata; a stream that has not applied anything
// yet reports no source time and an empty sequence.
func (b *Book) State() book.State {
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
		SourceSequence: map[string]string{},
		ReceivedAtMS:   b.lastReceivedMS,
		Bids:           []book.Level{},
		Asks:           []book.Level{},
	}
	if b.lastU > 0 || b.lastSeq > 0 {
		st.SourceSequence["u"] = fmt.Sprintf("%d", b.lastU)
		st.SourceSequence["seq"] = fmt.Sprintf("%d", b.lastSeq)
	}
	if b.lastEventMS > 0 {
		sourceTime := b.lastEventMS
		st.SourceTimeMS = &sourceTime
	}
	if b.eligible() {
		st.Quality = book.QualityReady
		st.Bids = sortedLevels(b.bids, true)
		st.Asks = sortedLevels(b.asks, false)
		return st
	}
	st.Quality = book.QualityInvalid
	st.Reason = b.blockedReason()
	return st
}

func (b *Book) blockedReason() string {
	if b.invalidCause != "" {
		return b.invalidCause
	}
	if !b.snapshotted {
		return book.ReasonSyncing
	}
	return book.ReasonEmptySide
}

// sortedLevels emits a side in contract order: bids descending, asks
// ascending. Emitted levels never carry a zero quantity.
func sortedLevels(side map[string]book.Level, descending bool) []book.Level {
	keys := make([]string, 0, len(side))
	for k := range side {
		keys = append(keys, k)
	}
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
