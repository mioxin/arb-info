// Package bybit maintains a normalized limit-order-book state from the
// Bybit v5 spot public orderbook.50 channel, following the recovery rules
// recorded in catalog.yaml: both sides are replaced on a snapshot, deltas
// carry absolute sizes with a zero size deleting the level, and a disconnect
// or capture loss invalidates the book until the next snapshot. The u/seq
// sequence numbers are recorded but never assumed contiguous. The live dial
// stays gated on the permissions matrix (catalog mode synthetic_only, no
// approved venue); this package replays recorded, wire-shaped fixtures only.
package bybit

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Config identifies the stream and sets the freshness limit.
type Config = l2.Config

// Book holds the applied state of one Bybit spot stream inside one capture
// epoch. Frames before the first snapshot, and any frame after an interrupt,
// are dropped: Bybit deltas are absolute, so a valid base requires a fresh
// snapshot, and the catalog forbids assuming cross-sequence contiguity.
type Book struct {
	core            *l2.Book
	lastU, lastSeq  uint64
	snapshotHistory []Frame
	invalidatedAtMS int64
}

// New returns a Book in the syncing state, awaiting its first snapshot.
func New(cfg Config) *Book {
	if cfg.Venue == "" {
		cfg.Venue = "bybit"
	}
	return &Book{core: l2.New(cfg)}
}

// Config reports the stream identity the Book was constructed with.
func (b *Book) Config() Config { return b.core.Config() }

// ApplySnapshot replaces both sides with the frame's levels and clears any
// invalidation. The topic must match the configured symbol.
func (b *Book) ApplySnapshot(f Frame, receivedAtMS int64) error {
	bids, asks, err := b.frameLevels(f, receivedAtMS, true)
	if err != nil {
		return err
	}
	if b.invalidatedAtMS > 0 && f.CTS < b.invalidatedAtMS {
		b.snapshotHistory = append(b.snapshotHistory, f)
		return nil
	}
	if b.core.Snapshotted() && f.Data.Seq < b.lastSeq {
		b.snapshotHistory = append(b.snapshotHistory, f)
		return nil
	}
	if b.core.Live() {
		if f.CTS < b.core.LastEventMS() || (f.Data.Seq == b.lastSeq && (f.Data.U < b.lastU || (f.CTS == b.core.LastEventMS() && f.Data.U == b.lastU))) {
			return nil
		}
		for _, prior := range b.snapshotHistory {
			if reflect.DeepEqual(prior, f) {
				return nil
			}
		}
	}
	if b.core.InvalidCause() != "" && f.CTS <= b.invalidatedAtMS {
		b.snapshotHistory = append(b.snapshotHistory, f)
		return nil
	}
	b.core.ReplaceAt(bids, asks, f.CTS, receivedAtMS)
	b.applySeq(f)
	b.snapshotHistory = append(b.snapshotHistory, f)
	return nil
}

// ApplyDelta sets each frame level to its absolute size, deleting zero
// levels. Deltas received without a valid base are dropped by contract:
// recovery requires a new snapshot.
func (b *Book) ApplyDelta(f Frame, receivedAtMS int64) error {
	bids, asks, err := b.frameLevels(f, receivedAtMS, false)
	if err != nil {
		b.invalidate(book.ReasonInvalidBook, receivedAtMS)
		return err
	}
	if !b.core.Live() {
		return nil
	}
	if b.invalidatedAtMS > 0 && f.CTS < b.invalidatedAtMS {
		return nil
	}
	if f.CTS < b.core.LastEventMS() ||
		f.Data.Seq < b.lastSeq ||
		(f.Data.Seq == b.lastSeq && f.Data.U <= b.lastU) {
		return nil
	}
	b.core.UpdateAt(bids, asks, f.CTS, receivedAtMS)
	b.applySeq(f)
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
		b.core.ObserveReceived(receivedAtMS)
		return nil
	}
	b.invalidate(cause, receivedAtMS)
	return nil
}

func (b *Book) invalidate(cause string, receivedAtMS int64) {
	cutoff := max(receivedAtMS, b.core.LastEventMS())
	if receivedAtMS < 0 || receivedAtMS > l2.MaxCounter {
		cutoff = b.core.LastEventMS()
		receivedAtMS = b.core.LastReceivedMS()
		cause = book.ReasonInvalidBook
	} else if b.invalidatedAtMS > cutoff {
		receivedAtMS = max(receivedAtMS, b.core.LastReceivedMS())
		cause = book.ReasonInvalidBook
	}
	b.invalidatedAtMS = max(b.invalidatedAtMS, cutoff)
	b.core.InvalidateAt(cause, receivedAtMS)
}

// NewEpoch retires the current epoch: the book stays invalid until a
// snapshot inside the new epoch arrives, and no old frame may re-enter.
func (b *Book) NewEpoch(epoch string, receivedAtMS int64) error {
	if err := b.core.NewEpochWithCause(epoch, receivedAtMS, book.ReasonSyncing); err != nil {
		return fmt.Errorf("bybit: %w", err)
	}
	b.invalidatedAtMS = 0
	b.lastU, b.lastSeq = 0, 0
	b.snapshotHistory = nil
	return nil
}

// applySeq records the frame's native sequence and recovery cutoff. lastSeq never
// decreases inside an epoch, and a snapshot below it returns before the
// history comparison, so history frames below it can never match again:
// dropping them keeps the checkpoint bounded without changing a decision.
func (b *Book) applySeq(f Frame) {
	b.lastU = f.Data.U
	b.lastSeq = f.Data.Seq
	b.snapshotHistory = slices.DeleteFunc(b.snapshotHistory, func(prior Frame) bool { return prior.Data.Seq < b.lastSeq })
	if b.invalidatedAtMS > 0 && f.CTS > b.invalidatedAtMS {
		b.invalidatedAtMS = f.CTS
	}
}

// frameLevels validates the wire identity and clocks before converting both sides.
func (b *Book) frameLevels(f Frame, receivedAtMS int64, snapshot bool) ([]book.Level, []book.Level, error) {
	if f.Topic != "orderbook.50."+b.Config().Symbol {
		return nil, nil, fmt.Errorf("bybit: frame topic %q does not match symbol %q", f.Topic, b.Config().Symbol)
	}
	if f.Data.Symbol != b.Config().Symbol {
		return nil, nil, fmt.Errorf("bybit: payload symbol %q does not match symbol %q", f.Data.Symbol, b.Config().Symbol)
	}
	if err := validateCounter(receivedAtMS, "received_at_ms"); err != nil {
		return nil, nil, err
	}
	if err := validateCounter(f.TS, "ts"); err != nil {
		return nil, nil, err
	}
	if err := validateCounter(f.CTS, "cts"); err != nil {
		return nil, nil, err
	}
	if f.CTS > receivedAtMS {
		return nil, nil, fmt.Errorf("bybit: event time %d is in the future of capture time %d", f.CTS, receivedAtMS)
	}
	if f.CTS == 0 {
		return nil, nil, fmt.Errorf("bybit: frame cts is missing")
	}
	if f.Data.U == 0 || f.Data.Seq == 0 {
		return nil, nil, fmt.Errorf("bybit: frame native sequence is missing")
	}
	bids, err := l2.OrderedLevels(f.Data.B, "bids", 2, snapshot)
	if err != nil {
		return nil, nil, fmt.Errorf("bybit: %w", err)
	}
	asks, err := l2.OrderedLevels(f.Data.A, "asks", 2, snapshot)
	if err != nil {
		return nil, nil, fmt.Errorf("bybit: %w", err)
	}
	if snapshot && (len(bids) == 0 || len(asks) == 0) {
		return nil, nil, fmt.Errorf("bybit: snapshot must carry both sides")
	}
	return bids, asks, nil
}

func validateCounter(v int64, name string) error {
	if v < 0 || v > l2.MaxCounter {
		return fmt.Errorf("bybit: %s %d outside counter range", name, v)
	}
	return nil
}

// Readiness reports the shared book freshness and structural status.
func (b *Book) Readiness(nowMS int64) (bool, string) { return b.core.Readiness(nowMS) }

// State emits the normalized book with Bybit's native sequence.
func (b *Book) State() book.State {
	var seq map[string]string
	if b.lastU > 0 || b.lastSeq > 0 {
		seq = map[string]string{"u": fmt.Sprint(b.lastU), "seq": fmt.Sprint(b.lastSeq)}
	}
	return b.core.State(seq)
}
