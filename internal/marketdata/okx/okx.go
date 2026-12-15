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
	if ev.Kind != KindEpoch {
		skip, err := b.core.Owned(ev.Epoch)
		if skip {
			return nil
		}
		if err != nil {
			if ev.Kind == KindUpdate {
				b.core.Invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
			}
			return fmt.Errorf("okx: %w", err)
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
			return fmt.Errorf("okx: %w", err)
		}
		b.hasSeq, b.lastPrev, b.lastSeq = false, 0, 0
		return nil
	}
	return fmt.Errorf("okx: unknown event kind %q", ev.Kind)
}

func (b *Book) check(ev Event) error {
	if ev.InstID != b.core.Config().Symbol {
		return fmt.Errorf("okx: instId %q does not match symbol %q", ev.InstID, b.core.Config().Symbol)
	}
	if err := l2.CheckClock(ev.EventMS, ev.ReceivedAtMS); err != nil {
		return fmt.Errorf("okx: %w", err)
	}
	return nil
}

func (b *Book) snapshot(ev Event) error {
	if err := b.check(ev); err != nil {
		return err
	}
	if ev.PrevSeq != -1 {
		return fmt.Errorf("okx: snapshot prevSeqId must be -1, got %d", ev.PrevSeq)
	}
	// An older snapshot (by venue time), or one of
	// the same time not newer by sequence, is a repeat or a straggler: it
	// must not roll the book back or renew freshness. A snapshot after a
	// sequence reset has a lower sequence but a newer time, and is applied.
	if b.core.Superseded(ev.EventMS, ev.Seq <= b.lastSeq) {
		return nil
	}
	b.core.Replace(ev.Bids, ev.Asks, ev.EventMS, ev.ReceivedAtMS)
	b.hasSeq, b.lastPrev, b.lastSeq = true, -1, ev.Seq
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
