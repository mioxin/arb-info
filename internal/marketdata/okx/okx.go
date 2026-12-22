// Package okx maintains a normalized order book from the OKX v5 public
// `books` channel, following catalog.yaml: a snapshot (prevSeqId -1)
// replaces both sides; an update must link its prevSeqId to the previous
// message's seqId, carries absolute sizes, and a zero size deletes the
// level. A linked update may lower seqId (a sequence reset after
// maintenance); an update with prevSeqId == seqId and no levels is a
// keep-alive. A broken link invalidates the book until a fresh snapshot.
// The `checksum` field is deprecated and always 0, so it is not verified.
//
// The live dial stays gated on the permissions matrix; this package
// replays recorded, wire-shaped lines only.
package okx

import (
	"fmt"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Channel is the subscribed OKX channel.
const Channel = "books"

// Book is one OKX stream: the shared core plus the sequence link.
type Book struct {
	core *l2.Book
	// hasSeq is set once a snapshot fixed the link; lastPrev and lastSeq
	// are the prevSeqId and seqId of the last applied message.
	hasSeq   bool
	lastPrev int64
	lastSeq  int64
}

// New returns a Book awaiting its first snapshot.
func New(cfg l2.Config) *Book {
	if cfg.Venue == "" {
		cfg.Venue = "okx"
	}
	return &Book{core: l2.New(cfg)}
}

// Apply feeds one recorded event into the Book.
func (b *Book) Apply(ev Event) error {
	apply, err := b.core.Admit(ev.control(), func() error { return b.check(ev) })
	if err != nil {
		return fmt.Errorf("okx: %w", err)
	}
	if ev.Kind == KindEpoch {
		b.hasSeq, b.lastPrev, b.lastSeq = false, 0, 0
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
	if ev.InstID != b.core.Config().Symbol {
		return fmt.Errorf("instId %q does not match symbol %q", ev.InstID, b.core.Config().Symbol)
	}
	return l2.CheckClock(ev.EventMS, ev.ReceivedAtMS)
}

func (b *Book) snapshot(ev Event) error {
	if ev.PrevSeq != -1 {
		return fmt.Errorf("okx: snapshot prevSeqId must be -1, got %d", ev.PrevSeq)
	}
	if !b.core.ReplaceSnapshot(ev.Bids, ev.Asks, ev.EventMS, ev.ReceivedAtMS, ev.Seq <= b.lastSeq) {
		return nil
	}
	b.hasSeq, b.lastPrev, b.lastSeq = true, -1, ev.Seq
	return nil
}

func (b *Book) update(ev Event) error {
	switch {
	case ev.PrevSeq == b.lastPrev && ev.Seq == b.lastSeq:
		return nil // the last applied message again
	case ev.PrevSeq != b.lastSeq:
		b.core.Invalidate(l2.CauseGap, ev.ReceivedAtMS)
		return nil
	case ev.PrevSeq == ev.Seq && len(ev.Bids) == 0 && len(ev.Asks) == 0:
		return nil // keep-alive: the book did not change
	case ev.PrevSeq == ev.Seq:
		// Only an empty keep-alive may repeat the sequence; levels under
		// an unchanged seqId cannot be ordered against the next update.
		b.core.Invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
		return nil
	}
	b.core.Update(ev.Bids, ev.Asks, ev.EventMS, ev.ReceivedAtMS)
	b.lastPrev, b.lastSeq = ev.PrevSeq, ev.Seq
	return nil
}

// Readiness reports whether calculations may consume the book at nowMS.
func (b *Book) Readiness(nowMS int64) (bool, string) { return b.core.Readiness(nowMS) }

// State emits book.state.v1 with seqId as the source sequence.
func (b *Book) State() book.State {
	var seq map[string]string
	if b.hasSeq {
		seq = map[string]string{"seqId": fmt.Sprint(b.lastSeq)}
	}
	return b.core.State(seq)
}

// Version is the current book_version.
func (b *Book) Version() int64 { return b.core.Version() }

// Epoch is the current connection generation.
func (b *Book) Epoch() string { return b.core.Epoch() }
