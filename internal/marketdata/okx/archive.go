package okx

import (
	"encoding/json"
	"fmt"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// FormatBooks is the archive format of recorded OKX `books` lines: the
// original push plus the recorder's receivedAtMs, and control lines.
const FormatBooks = "okx-books-v1"

// Saved is the complete reducer state of a Book.
type Saved struct {
	l2.Saved
	HasSeq   bool  `json:"has_seq"`
	LastPrev int64 `json:"last_prev_seq_id"`
	LastSeq  int64 `json:"last_seq_id"`
}

// Save returns a deep copy of the reducer state.
func (b *Book) Save() Saved {
	return Saved{Saved: b.core.Save(), HasSeq: b.hasSeq, LastPrev: b.lastPrev, LastSeq: b.lastSeq}
}

// Restore rebuilds a Book from a saved state.
func Restore(s Saved) (*Book, error) {
	core, err := l2.Restore(s.Saved)
	if err != nil {
		return nil, fmt.Errorf("okx: %w", err)
	}
	if s.LastPrev < -1 || s.LastSeq < 0 {
		return nil, fmt.Errorf("okx: saved sequence %d/%d out of range", s.LastPrev, s.LastSeq)
	}
	if s.Snapshotted && !s.HasSeq {
		return nil, fmt.Errorf("okx: saved book is snapshotted without a sequence")
	}
	return &Book{core: core, hasSeq: s.HasSeq, lastPrev: s.LastPrev, lastSeq: s.LastSeq}, nil
}

// BooksFormat is the okx-books-v1 archive format.
var BooksFormat = archive.Format{
	Name: FormatBooks,
	Restore: func(raw json.RawMessage) (archive.Reducer, error) {
		var s Saved
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		b, err := Restore(s)
		if err != nil {
			return nil, err
		}
		return NewReducer(b), nil
	},
}

// NewReducer adapts a Book to the archive Reducer seam.
func NewReducer(b *Book) archive.Reducer { return reducer{b} }

type reducer struct{ b *Book }

func (r reducer) Decode(raw []byte) (archive.Record, error) {
	ev, err := DecodeLine(raw)
	if err != nil {
		return archive.Record{}, err
	}
	rec := archive.Record{AtMS: ev.ReceivedAtMS, Epoch: ev.Epoch, Event: ev}
	if ev.Kind == KindSnapshot || ev.Kind == KindUpdate {
		rec.HasSeq, rec.FirstSeq, rec.LastSeq = true, uint64(ev.Seq), uint64(ev.Seq)
	}
	return rec, nil
}

func (r reducer) Apply(rec archive.Record) error {
	ev, ok := rec.Event.(Event)
	if !ok {
		return fmt.Errorf("okx: %T is not a %s event", rec.Event, FormatBooks)
	}
	return r.b.Apply(ev)
}

func (r reducer) State() book.State                    { return r.b.State() }
func (r reducer) Readiness(nowMS int64) (bool, string) { return r.b.Readiness(nowMS) }
func (r reducer) Version() int64                       { return r.b.Version() }
func (r reducer) Epoch() string                        { return r.b.Epoch() }

func (r reducer) Save() archive.Saved {
	s := r.b.Save()
	quality := book.QualityInvalid
	if r.b.core.Eligible() {
		quality = book.QualityReady
	}
	return archive.Saved{
		Format: FormatBooks,
		Value:  s,
		Info:   archive.CheckpointInfo{Epoch: s.Config.Epoch, BookVersion: s.BookVersion, Quality: quality},
	}
}
