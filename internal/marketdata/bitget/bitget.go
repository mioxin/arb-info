// Package bitget maintains a normalized order book from the Bitget UTA
// public `books` channel, following catalog.yaml: a snapshot replaces both
// sides; the first update after it is accepted when
// pseq <= snapshot.seq <= seq; every later update must link its pseq to the
// previous update's seq. Sizes are absolute and a zero size deletes the
// level. A broken link or a sequence reset (pseq 0, or a seq that does not
// advance) invalidates the book until a fresh snapshot. The channel carries
// no checksum. Sequence numbers exceed 2^53, so they are kept as uint64 and
// never pass through a float.
//
// The live dial stays gated on the permissions matrix; this package
// replays recorded, wire-shaped lines only.
package bitget

import (
	"fmt"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Topic and InstType identify the subscribed channel.
const (
	Topic    = "books"
	InstType = "spot"
)

// Book is one Bitget stream: the shared core plus the sequence link.
type Book struct {
	core *l2.Book
	// hasSeq is set once a snapshot fixed the link; bridged once the first
	// update linked to the snapshot. lastPseq and lastSeq are the pseq and
	// seq of the last applied message.
	hasSeq   bool
	bridged  bool
	lastPseq uint64
	lastSeq  uint64
}

// New returns a Book awaiting its first snapshot.
func New(cfg l2.Config) *Book {
	if cfg.Venue == "" {
		cfg.Venue = "bitget"
	}
	return &Book{core: l2.New(cfg)}
}

// Apply feeds one recorded event into the Book.
func (b *Book) Apply(ev Event) error {
	if ev.Kind != KindEpoch {
		skip, err := b.core.Owned(ev.Epoch)
		if skip {
			return nil
		}
		if err != nil {
			if ev.Kind == KindUpdate {
				b.core.Invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
			}
			return fmt.Errorf("bitget: %w", err)
		}
	}
	switch ev.Kind {
	case KindSnapshot:
		return b.snapshot(ev)
	case KindUpdate:
		return b.update(ev)
	case KindInterrupt:
		return b.core.Interrupt(ev.Reason, ev.ReceivedAtMS)
	case KindEpoch:
		if err := b.core.NewEpoch(ev.Epoch, ev.ReceivedAtMS); err != nil {
			return fmt.Errorf("bitget: %w", err)
		}
		b.hasSeq, b.bridged, b.lastPseq, b.lastSeq = false, false, 0, 0
		return nil
	}
	return fmt.Errorf("bitget: unknown event kind %q", ev.Kind)
}

func (b *Book) check(ev Event) error {
	if ev.Symbol != b.core.Config().Symbol {
		return fmt.Errorf("bitget: symbol %q does not match %q", ev.Symbol, b.core.Config().Symbol)
	}
	if err := l2.CheckClock(ev.EventMS, ev.ReceivedAtMS); err != nil {
		return fmt.Errorf("bitget: %w", err)
	}
	return nil
}

func (b *Book) snapshot(ev Event) error {
	if err := b.check(ev); err != nil {
		return err
	}
	// An older snapshot (by venue time), or one of
	// the same time not newer by sequence, is a repeat or a straggler: it
	// must not roll the book back or renew freshness. A snapshot after a
	// sequence reset has a lower sequence but a newer time, and is applied.
	if b.core.Superseded(ev.EventMS, ev.Seq <= b.lastSeq) {
		return nil
	}
	b.core.Replace(ev.Bids, ev.Asks, ev.EventMS, ev.ReceivedAtMS)
	b.hasSeq, b.bridged, b.lastPseq, b.lastSeq = true, false, ev.Pseq, ev.Seq
	return nil
}

func (b *Book) update(ev Event) error {
	if err := b.check(ev); err != nil {
		b.core.Invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
		return err
	}
	if !b.core.Live() {
		return nil // no valid base: recovery needs a new snapshot
	}
	if !b.bridged {
		switch {
		case ev.Pseq == 0:
			// A reset before the bridge: its small seqs would otherwise
			// pass as "contained" and later re-bridge onto a foreign
			// sequence space.
			b.core.Invalidate(l2.CauseReset, ev.ReceivedAtMS)
			return nil
		case ev.Seq <= b.lastSeq:
			return nil // already contained in the snapshot
		case ev.Pseq > b.lastSeq:
			b.core.Invalidate(l2.CauseGap, ev.ReceivedAtMS)
			return nil
		}
		b.bridged = true
	} else {
		switch {
		case ev.Pseq == b.lastPseq && ev.Seq == b.lastSeq:
			return nil // the last applied message again
		case ev.Pseq == 0 || (ev.Pseq == b.lastSeq && ev.Seq <= ev.Pseq):
			b.core.Invalidate(l2.CauseReset, ev.ReceivedAtMS)
			return nil
		case ev.Pseq != b.lastSeq:
			b.core.Invalidate(l2.CauseGap, ev.ReceivedAtMS)
			return nil
		}
	}
	b.core.Update(ev.Bids, ev.Asks, ev.EventMS, ev.ReceivedAtMS)
	b.lastPseq, b.lastSeq = ev.Pseq, ev.Seq
	return nil
}

// Readiness reports whether calculations may consume the book at nowMS.
func (b *Book) Readiness(nowMS int64) (bool, string) { return b.core.Readiness(nowMS) }

// State emits book.state.v1 with seq as the source sequence.
func (b *Book) State() book.State {
	var seq map[string]string
	if b.hasSeq {
		seq = map[string]string{"seq": fmt.Sprint(b.lastSeq)}
	}
	return b.core.State(seq)
}

// Version is the current book_version.
func (b *Book) Version() int64 { return b.core.Version() }

// Epoch is the current connection generation.
func (b *Book) Epoch() string { return b.core.Epoch() }
