package bitget

import (
	"encoding/json"
	"fmt"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// FormatBooks is the archive format of recorded Bitget UTA `books` lines: the
// original push plus the recorder's receivedAtMs, and control lines.
const FormatBooks = "bitget-books-v1"

// Saved is the complete reducer state of a Book.
type Saved struct {
	l2.Saved
	HasSeq   bool   `json:"has_seq"`
	Bridged  bool   `json:"bridged"`
	LastPseq uint64 `json:"last_pseq"`
	LastSeq  uint64 `json:"last_seq"`
}

// Save returns a deep copy of the reducer state.
func (b *Book) Save() Saved {
	return Saved{Saved: b.core.Save(), HasSeq: b.hasSeq, Bridged: b.bridged, LastPseq: b.lastPseq, LastSeq: b.lastSeq}
}

// Restore rebuilds a Book from a saved state.
func Restore(s Saved) (*Book, error) {
	core, err := l2.Restore(s.Saved)
	if err != nil {
		return nil, fmt.Errorf("bitget: %w", err)
	}
	if (s.Bridged || s.Snapshotted) && !s.HasSeq {
		return nil, fmt.Errorf("bitget: saved book is snapshotted or bridged without a sequence")
	}
	return &Book{core: core, hasSeq: s.HasSeq, bridged: s.Bridged, lastPseq: s.LastPseq, lastSeq: s.LastSeq}, nil
}

// BooksFormat is the bitget-books-v1 archive format.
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
		rec.HasSeq, rec.FirstSeq, rec.LastSeq = true, ev.Seq, ev.Seq
	}
	return rec, nil
}

func (r reducer) Apply(rec archive.Record) error {
	ev, ok := rec.Event.(Event)
	if !ok {
		return fmt.Errorf("bitget: %T is not a %s event", rec.Event, FormatBooks)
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
