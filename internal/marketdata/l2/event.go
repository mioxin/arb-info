package l2

import (
	"encoding/json"
	"fmt"

	"github.com/mioxin/arb-info/internal/book"
)

const (
	KindSnapshot  = "snapshot"
	KindUpdate    = "update"
	KindEpoch     = "epoch"
	KindInterrupt = "interrupt"
	maxLineBytes  = 1 << 20
)

// Envelope holds recorder fields alongside the venue's typed push fields.
type Envelope struct {
	Kind         *string `json:"kind"`
	Epoch        *string `json:"epoch"`
	Reason       *string `json:"reason"`
	ReceivedAtMS *int64  `json:"receivedAtMs"`
}

// Control carries the recorder metadata used during dispatch and archiving.
type Control struct {
	Kind, Epoch, Reason string
	ReceivedAtMS        int64
}

// Decode unmarshals the whole line once, including any venue fields on wire.
func (w *Envelope) Decode(raw []byte, wire any, venue string) (Control, error) {
	if len(raw) > maxLineBytes {
		return Control{}, fmt.Errorf("%s: line of %d bytes exceeds %d", venue, len(raw), maxLineBytes)
	}
	if err := json.Unmarshal(raw, wire); err != nil {
		return Control{}, fmt.Errorf("%s: decode: %w", venue, err)
	}
	if w.ReceivedAtMS == nil {
		return Control{}, fmt.Errorf("%s: receivedAtMs is required", venue)
	}
	c := Control{ReceivedAtMS: *w.ReceivedAtMS}
	if w.Epoch != nil {
		c.Epoch = *w.Epoch
	}
	if w.Kind == nil {
		return c, nil
	}
	c.Kind = *w.Kind
	switch c.Kind {
	case KindInterrupt:
		if w.Reason != nil {
			c.Reason = *w.Reason
		}
	case KindEpoch:
		if c.Epoch == "" {
			return Control{}, fmt.Errorf("%s: epoch line requires an epoch id", venue)
		}
	default:
		return Control{}, fmt.Errorf("%s: unknown kind %q", venue, c.Kind)
	}
	return c, nil
}

// Dispatch checks ownership before touching the active stream. Invalid updates
// invalidate their base, while invalid snapshots leave the prior book intact.
func Dispatch[E any](b *Book, venue string, c Control, ev E, check, snapshot, update func(E) error, reset func()) error {
	if c.Kind == KindEpoch {
		if err := b.NewEpoch(c.Epoch, c.ReceivedAtMS); err != nil {
			return fmt.Errorf("%s: %w", venue, err)
		}
		reset()
		return nil
	}
	skip, err := b.Owned(c.Epoch)
	if skip {
		return nil
	}
	if err == nil && (c.Kind == KindSnapshot || c.Kind == KindUpdate) {
		err = check(ev)
	}
	if err != nil {
		if c.Kind == KindUpdate {
			b.Invalidate(book.ReasonInvalidBook, c.ReceivedAtMS)
		}
		return fmt.Errorf("%s: %w", venue, err)
	}
	switch c.Kind {
	case KindInterrupt:
		return b.Interrupt(c.Reason, c.ReceivedAtMS)
	case KindSnapshot:
		return snapshot(ev)
	case KindUpdate:
		if b.Live() {
			return update(ev)
		}
		return nil
	default:
		return fmt.Errorf("%s: unknown event kind %q", venue, c.Kind)
	}
}

// ReplaceSnapshot accepts the first snapshot and snapshots newer than the base.
func (b *Book) ReplaceSnapshot(bids, asks []book.Level, eventMS, receivedMS int64, seqNotNewer bool) bool {
	if b.Superseded(eventMS, seqNotNewer) {
		return false
	}
	b.Replace(bids, asks, eventMS, receivedMS)
	return true
}
