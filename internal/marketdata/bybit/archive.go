package bybit

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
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
	s := Saved{
		Config:          b.cfg,
		Snapshotted:     b.snapshotted,
		InvalidCause:    b.invalidCause,
		LastU:           b.lastU,
		LastSeq:         b.lastSeq,
		BookVersion:     b.bookVersion,
		LastEventMS:     b.lastEventMS,
		LastReceivedMS:  b.lastReceivedMS,
		InvalidatedAtMS: b.invalidatedAtMS,
		RequireEpoch:    b.requireEpoch,
		RetiredEpochs:   make([]string, 0, len(b.retiredEpochs)),
		SnapshotHistory: make([]Frame, 0, len(b.snapshotHistory)),
		Bids:            sortedLevels(b.bids, true),
		Asks:            sortedLevels(b.asks, false),
	}
	for epoch := range b.retiredEpochs {
		s.RetiredEpochs = append(s.RetiredEpochs, epoch)
	}
	slices.Sort(s.RetiredEpochs)
	for _, f := range b.snapshotHistory {
		s.SnapshotHistory = append(s.SnapshotHistory, cloneFrame(f))
	}
	return s
}

// Restore rebuilds a Book from a saved state, validating what the live
// path validates on the way in, so a damaged checkpoint fails here instead
// of producing a plausible but wrong book.
func Restore(s Saved) (*Book, error) {
	b := New(s.Config)
	if b.cfg != s.Config {
		return nil, fmt.Errorf("bybit: saved config is missing defaults")
	}
	for name, v := range map[string]int64{
		"book_version": s.BookVersion, "last_event_ms": s.LastEventMS,
		"last_received_ms": s.LastReceivedMS, "invalidated_at_ms": s.InvalidatedAtMS,
	} {
		if err := validateCounter(v, name); err != nil {
			return nil, err
		}
	}
	bids, err := restoreSide(s.Bids, "bids")
	if err != nil {
		return nil, err
	}
	asks, err := restoreSide(s.Asks, "asks")
	if err != nil {
		return nil, err
	}
	b.snapshotted = s.Snapshotted
	b.invalidCause = s.InvalidCause
	b.lastU, b.lastSeq = s.LastU, s.LastSeq
	b.bookVersion = s.BookVersion
	b.lastEventMS, b.lastReceivedMS = s.LastEventMS, s.LastReceivedMS
	b.invalidatedAtMS = s.InvalidatedAtMS
	b.requireEpoch = s.RequireEpoch
	b.bids, b.asks = bids, asks
	for _, epoch := range s.RetiredEpochs {
		b.retiredEpochs[epoch] = struct{}{}
	}
	for _, f := range s.SnapshotHistory {
		b.snapshotHistory = append(b.snapshotHistory, cloneFrame(f))
	}
	return b, nil
}

func restoreSide(levels []book.Level, name string) (map[string]book.Level, error) {
	side := make(map[string]book.Level, len(levels))
	for _, l := range levels {
		if err := validateLevelPair([]string{l.Price, l.Quantity}, name, true); err != nil {
			return nil, err
		}
		side[canonicalPrice(l.Price)] = l
	}
	if len(side) != len(levels) {
		return nil, fmt.Errorf("bybit: saved %s repeat a price level", name)
	}
	return side, nil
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
func (b *Book) Version() int64 { return b.bookVersion }

// Epoch is the current connection generation.
func (b *Book) Epoch() string { return b.cfg.Epoch }

// OrderbookFormat is the bybit-orderbook-v1 archive format.
var OrderbookFormat = archive.Format{
	Name: FormatOrderbook,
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

func (r reducer) Decode(line []byte) (archive.Record, error) {
	ev, err := DecodeLine(line)
	if err != nil {
		return archive.Record{}, err
	}
	rec := archive.Record{AtMS: ev.ReceivedAtMS, Epoch: ev.Epoch, Event: ev}
	if ev.Kind == KindSnapshot || ev.Kind == KindDelta {
		rec.HasSeq, rec.FirstSeq, rec.LastSeq = true, ev.Frame.Data.U, ev.Frame.Data.U
	}
	return rec, nil
}

func (r reducer) Apply(rec archive.Record) error {
	ev, ok := rec.Event.(Event)
	if !ok {
		return fmt.Errorf("bybit: %T is not a %s event", rec.Event, FormatOrderbook)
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
	if r.b.eligible() {
		quality = book.QualityReady
	}
	return archive.Saved{
		Format: FormatOrderbook,
		Value:  s,
		Info:   archive.CheckpointInfo{Epoch: s.Config.Epoch, BookVersion: s.BookVersion, Quality: quality},
	}
}
