package bybit

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// FormatOrderbook is the archive format of recorded Bybit orderbook.50
// lines: native frames plus the recorder's receivedAtMs and control lines.
const FormatOrderbook = "bybit-orderbook-v1"

// Saved is the complete reducer state of a Book. A Book restored from it
// continues exactly as the original would.
type Saved struct {
	Config          Config       `json:"config"`
	Snapshotted     bool         `json:"snapshotted"`
	InvalidCause    string       `json:"invalid_cause,omitempty"`
	LastU           uint64       `json:"last_u"`
	LastSeq         uint64       `json:"last_seq"`
	BookVersion     int64        `json:"book_version"`
	LastEventMS     int64        `json:"last_event_ms"`
	LastReceivedMS  int64        `json:"last_received_ms"`
	InvalidatedAtMS int64        `json:"invalidated_at_ms"`
	RequireEpoch    bool         `json:"require_epoch"`
	RetiredEpochs   []string     `json:"retired_epochs"`
	SnapshotHistory []Frame      `json:"snapshot_history"`
	Bids            []book.Level `json:"bids"`
	Asks            []book.Level `json:"asks"`
}

// Save returns a deep copy of the reducer state. Sides are sorted and the
// retired epochs ordered, so equal books save to equal JSON.
func (b *Book) Save() Saved {
	core := b.core.Save()
	s := Saved{
		Config:          core.Config,
		Snapshotted:     core.Snapshotted,
		InvalidCause:    core.InvalidCause,
		LastU:           b.lastU,
		LastSeq:         b.lastSeq,
		BookVersion:     core.BookVersion,
		LastEventMS:     core.LastEventMS,
		LastReceivedMS:  core.LastReceivedMS,
		InvalidatedAtMS: b.invalidatedAtMS,
		RequireEpoch:    core.RequireEpoch,
		RetiredEpochs:   core.RetiredEpochs,
		SnapshotHistory: make([]Frame, 0, len(b.snapshotHistory)),
		Bids:            core.Bids,
		Asks:            core.Asks,
	}
	for _, f := range b.snapshotHistory {
		s.SnapshotHistory = append(s.SnapshotHistory, cloneFrame(f))
	}
	return s
}

// Restore rebuilds a Book from a saved state, validating what the live
// path validates on the way in, so a damaged checkpoint fails here instead
// of producing a plausible but wrong book.
func Restore(s Saved) (*Book, error) {
	if err := validateCounter(s.InvalidatedAtMS, "invalidated_at_ms"); err != nil {
		return nil, err
	}
	core, err := l2.Restore(l2.Saved{
		Config: s.Config, Snapshotted: s.Snapshotted, InvalidCause: s.InvalidCause, BookVersion: s.BookVersion,
		LastEventMS: s.LastEventMS, LastReceivedMS: s.LastReceivedMS, RequireEpoch: s.RequireEpoch, RetiredEpochs: s.RetiredEpochs,
		Bids: s.Bids, Asks: s.Asks,
	})
	if err != nil {
		return nil, fmt.Errorf("bybit: %w", err)
	}
	b := &Book{core: core, lastU: s.LastU, lastSeq: s.LastSeq, invalidatedAtMS: s.InvalidatedAtMS}
	for _, f := range s.SnapshotHistory {
		b.snapshotHistory = append(b.snapshotHistory, cloneFrame(f))
	}
	return b, nil
}

func cloneFrame(f Frame) Frame {
	f.Data.B = clonePairs(f.Data.B)
	f.Data.A = clonePairs(f.Data.A)
	return f
}

func clonePairs(pairs [][]string) [][]string {
	if pairs == nil {
		return nil
	}
	out := make([][]string, len(pairs))
	for i, p := range pairs {
		out[i] = slices.Clone(p)
	}
	return out
}

// DecodeLine decodes one archived line with the field rules LoadEvents
// applies; unlike the streaming loader it rejects trailing data.
func DecodeLine(line []byte) (Event, error) {
	if len(line) > maxLineBytes {
		return Event{}, fmt.Errorf("bybit: line of %d bytes exceeds %d", len(line), maxLineBytes)
	}
	var w eventWire
	if err := json.Unmarshal(line, &w); err != nil {
		return Event{}, fmt.Errorf("bybit: decode event: %w", err)
	}
	return resolve(w, 0)
}

// Version is the current book_version, cheaper than building a State.
func (b *Book) Version() int64 { return b.core.Version() }

// Epoch is the current connection generation.
func (b *Book) Epoch() string { return b.core.Epoch() }

// OrderbookFormat is the bybit-orderbook-v1 archive format.
var OrderbookFormat = l2.ArchiveFormat(FormatOrderbook, Restore, NewReducer)

// NewReducer adapts a Book to the archive Reducer seam.
func NewReducer(b *Book) archive.Reducer {
	return l2.NewReducer(b, b.core, "bybit", FormatOrderbook, DecodeLine, func(ev Event) (l2.Control, uint64) {
		kind := ev.Kind
		if kind == KindDelta {
			kind = l2.KindUpdate
		}
		return l2.Control{Kind: kind, Epoch: ev.Epoch, ReceivedAtMS: ev.ReceivedAtMS}, ev.Frame.Data.U
	})
}
