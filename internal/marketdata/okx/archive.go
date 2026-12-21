package okx

import (
	"fmt"

	"github.com/mioxin/arb-info/internal/archive"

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
var BooksFormat = l2.ArchiveFormat(FormatBooks, Restore, NewReducer)

// NewReducer adapts a Book to the archive Reducer seam.
func NewReducer(b *Book) archive.Reducer {
	return l2.NewReducer(b, b.core, "okx", FormatBooks, DecodeLine, func(ev Event) (l2.Control, uint64) { return ev.control(), uint64(ev.Seq) })
}
