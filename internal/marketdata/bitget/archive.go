package bitget

import (
	"fmt"

	"github.com/mioxin/arb-info/internal/archive"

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
var BooksFormat = l2.ArchiveFormat(FormatBooks, Restore, NewReducer)

// NewReducer adapts a Book to the archive Reducer seam.
func NewReducer(b *Book) archive.Reducer {
	return l2.NewReducer(b, b.core, "bitget", FormatBooks, DecodeLine, func(ev Event) (l2.Control, uint64) { return ev.control(), ev.Seq })
}
