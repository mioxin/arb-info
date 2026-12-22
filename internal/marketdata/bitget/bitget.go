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
	apply, err := b.core.Admit(ev.control(), func() error { return b.check(ev) })
	if err != nil {
		return fmt.Errorf("bitget: %w", err)
	}
	if ev.Kind == KindEpoch {
		b.hasSeq, b.bridged, b.lastPseq, b.lastSeq = false, false, 0, 0
	}
	if !apply {
		return nil
	}
	if ev.Kind == KindSnapshot {
		return b.snapshot(ev)
	}
	return b.update(ev)
}

func (b *Book) check(ev Event) error {
	if ev.Symbol != b.core.Config().Symbol {
		return fmt.Errorf("symbol %q does not match %q", ev.Symbol, b.core.Config().Symbol)
	}
	return l2.CheckClock(ev.EventMS, ev.ReceivedAtMS)
}

func (b *Book) snapshot(ev Event) error {
	if !b.core.ReplaceSnapshot(ev.Bids, ev.Asks, ev.EventMS, ev.ReceivedAtMS, ev.Seq <= b.lastSeq) {
		return nil
	}
	b.hasSeq, b.bridged, b.lastPseq, b.lastSeq = true, false, ev.Pseq, ev.Seq
	return nil
}

func (b *Book) update(ev Event) error {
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
