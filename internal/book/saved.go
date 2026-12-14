package book

import (
	"fmt"
	"slices"
)

// Saved is the complete reducer state of a Book: everything that decides
// how the next event is applied and what State and Readiness report. A
// Book restored from it continues exactly as the original would, which is
// what lets an archive segment start from a checkpoint instead of from the
// beginning of the stream.
type Saved struct {
	Config         Config       `json:"config"`
	Snapshotted    bool         `json:"snapshotted"`
	Ready          bool         `json:"ready"`
	InvalidCause   string       `json:"invalid_cause,omitempty"`
	LastUpdateID   uint64       `json:"last_update_id"`
	LastSeqKey     string       `json:"last_seq_key,omitempty"`
	BookVersion    int64        `json:"book_version"`
	LastEventMS    int64        `json:"last_event_ms"`
	LastReceivedMS int64        `json:"last_received_ms"`
	Bids           []Level      `json:"bids"`
	Asks           []Level      `json:"asks"`
	RetiredEpochs  []string     `json:"retired_epochs"`
	Buffer         []SavedDelta `json:"buffer"`
}

// SavedDelta is one delta buffered while the book waits for a snapshot.
type SavedDelta struct {
	Epoch        string  `json:"epoch,omitempty"`
	StartSeq     uint64  `json:"start_seq"`
	EndSeq       uint64  `json:"end_seq"`
	EventTimeMS  int64   `json:"event_time_ms"`
	Bids         []Level `json:"bids"`
	Asks         []Level `json:"asks"`
	ReceivedAtMS int64   `json:"received_at_ms"`
}

// Save returns a deep copy of the reducer state. Sides are sorted and the
// retired epochs ordered, so equal books save to equal JSON.
func (b *Book) Save() Saved {
	s := Saved{
		Config:         b.cfg,
		Snapshotted:    b.snapshotted,
		Ready:          b.ready,
		InvalidCause:   b.invalidCause,
		LastUpdateID:   b.lastUpdateID,
		LastSeqKey:     b.lastSeqKey,
		BookVersion:    b.bookVersion,
		LastEventMS:    b.lastEventMS,
		LastReceivedMS: b.lastReceivedMS,
		Bids:           sortedLevels(b.sides["bids"], true),
		Asks:           sortedLevels(b.sides["asks"], false),
		RetiredEpochs:  make([]string, 0, len(b.retiredEpochs)),
		Buffer:         make([]SavedDelta, 0, len(b.buffer)),
	}
	for epoch := range b.retiredEpochs {
		s.RetiredEpochs = append(s.RetiredEpochs, epoch)
	}
	slices.Sort(s.RetiredEpochs)
	for _, bd := range b.buffer {
		s.Buffer = append(s.Buffer, SavedDelta{
			Epoch:        bd.delta.Epoch,
			StartSeq:     bd.delta.StartSeq,
			EndSeq:       bd.delta.EndSeq,
			EventTimeMS:  bd.delta.EventTimeMS,
			Bids:         slices.Clone(bd.delta.Bids),
			Asks:         slices.Clone(bd.delta.Asks),
			ReceivedAtMS: bd.at,
		})
	}
	return s
}

// Restore rebuilds a Book from a saved state. It validates what the live
// path would have validated on the way in, so a damaged checkpoint fails
// here instead of producing a plausible but wrong book.
func Restore(s Saved) (*Book, error) {
	b := New(s.Config)
	if b.cfg != s.Config {
		return nil, fmt.Errorf("book: saved config is missing defaults")
	}
	if s.BookVersion < 1 || s.BookVersion > maxCounter {
		return nil, fmt.Errorf("book: saved book_version %d out of range", s.BookVersion)
	}
	if len(s.Buffer) > s.Config.BufferLimit {
		return nil, fmt.Errorf("book: saved buffer holds %d deltas, limit %d", len(s.Buffer), s.Config.BufferLimit)
	}
	if err := validateSide(s.Bids, "bids", true); err != nil {
		return nil, err
	}
	if err := validateSide(s.Asks, "asks", true); err != nil {
		return nil, err
	}
	b.snapshotted = s.Snapshotted
	b.ready = s.Ready
	b.invalidCause = s.InvalidCause
	b.lastUpdateID = s.LastUpdateID
	b.lastSeqKey = s.LastSeqKey
	b.bookVersion = s.BookVersion
	b.lastEventMS = s.LastEventMS
	b.lastReceivedMS = s.LastReceivedMS
	b.sides["bids"] = sideMap(s.Bids)
	b.sides["asks"] = sideMap(s.Asks)
	if len(b.sides["bids"]) != len(s.Bids) || len(b.sides["asks"]) != len(s.Asks) {
		return nil, fmt.Errorf("book: saved side repeats a price level")
	}
	for _, epoch := range s.RetiredEpochs {
		b.retiredEpochs[epoch] = true
	}
	for _, sd := range s.Buffer {
		if err := validateSide(sd.Bids, "bids", false); err != nil {
			return nil, err
		}
		if err := validateSide(sd.Asks, "asks", false); err != nil {
			return nil, err
		}
		b.buffer = append(b.buffer, bufferedDelta{
			delta: Delta{
				Epoch:       sd.Epoch,
				StartSeq:    sd.StartSeq,
				EndSeq:      sd.EndSeq,
				EventTimeMS: sd.EventTimeMS,
				Bids:        slices.Clone(sd.Bids),
				Asks:        slices.Clone(sd.Asks),
			},
			at: sd.ReceivedAtMS,
		})
	}
	return b, nil
}

// Apply routes one decoded stream event to the reducer. It is the single
// entry point shared by the live market loop and archive replay, so both
// make the same decision for every recorded line.
func (b *Book) Apply(e Event) error {
	return apply(b, e)
}

// Version is the current book_version, cheaper than building a State.
func (b *Book) Version() int64 { return b.bookVersion }

// Epoch is the current connection generation.
func (b *Book) Epoch() string { return b.cfg.Epoch }
