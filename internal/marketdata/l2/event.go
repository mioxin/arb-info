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

// DecodeLine unmarshals one recorded line of bounded size into the venue's
// wire struct and rejects trailing data.
func DecodeLine(raw []byte, wire any) error {
	if len(raw) > maxLineBytes {
		return fmt.Errorf("line of %d bytes exceeds %d", len(raw), maxLineBytes)
	}
	if err := json.Unmarshal(raw, wire); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// Control validates the recorder fields. An empty Kind marks a venue push,
// whose own fields the venue validates.
func (w Envelope) Control() (Control, error) {
	if w.ReceivedAtMS == nil {
		return Control{}, fmt.Errorf("receivedAtMs is required")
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
			return Control{}, fmt.Errorf("epoch id is required")
		}
	default:
		return Control{}, fmt.Errorf("unknown kind %q", c.Kind)
	}
	return c, nil
}

// Admit applies a control line to the book, or decides whether the venue may
// apply its snapshot or update: apply is false for a frame of a retired epoch
// and for an update without a valid base. check validates the frame's identity
// and clocks. An invalid update invalidates its base, while an invalid
// snapshot leaves the prior book intact.
func (b *Book) Admit(c Control, check func() error) (apply bool, err error) {
	if c.Kind == KindEpoch {
		return false, b.NewEpoch(c.Epoch, c.ReceivedAtMS)
	}
	skip, err := b.Owned(c.Epoch)
	if skip {
		return false, nil
	}
	if err == nil && (c.Kind == KindSnapshot || c.Kind == KindUpdate) {
		err = check()
	}
	if err != nil {
		if c.Kind == KindUpdate {
			b.Invalidate(book.ReasonInvalidBook, c.ReceivedAtMS)
		}
		return false, err
	}
	switch c.Kind {
	case KindInterrupt:
		return false, b.Interrupt(c.Reason, c.ReceivedAtMS)
	case KindSnapshot:
		return true, nil
	case KindUpdate:
		return b.Live(), nil
	}
	return false, fmt.Errorf("unknown event kind %q", c.Kind)
}

// ReplaceSnapshot installs a snapshot unless it is a repeat or a straggler,
// which must not roll the book back or renew freshness. A snapshot after a
// sequence reset has a lower sequence but a newer time, and is applied.
func (b *Book) ReplaceSnapshot(bids, asks []book.Level, eventMS, receivedMS int64, seqNotNewer bool) bool {
	if b.Superseded(eventMS, seqNotNewer) {
		return false
	}
	b.Replace(bids, asks, eventMS, receivedMS)
	return true
}
