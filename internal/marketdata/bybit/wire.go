package bybit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/mioxin/arb-info/internal/book"
)

// wirePattern is the exact decimal form shared by the v1 contracts:
// no leading zeros, optional fraction, no exponent.
var wirePattern = regexp.MustCompile(`^(0|[1-9][0-9]*)([.][0-9]+)?$`)

// Loader caps keep fixture ingestion bounded: no line, event or byte count
// can grow without limit.
const (
	maxLineBytes  = 1 << 20
	maxTotalBytes = 64 << 20
	maxEvents     = 1 << 20
)

// FrameKind enumerates the replay stream's control vocabulary. Depth
// payloads keep the venue's documented wire fields (topic, type, ts, cts,
// data with s/u/seq/b/a) so replay exercises the same decode path as native
// transport: an original Bybit frame decodes without a recorder envelope.
const (
	KindSnapshot  = "snapshot"
	KindDelta     = "delta"
	KindInterrupt = "interrupt"
	KindEpoch     = "epoch"
)

// Frame is one decoded Bybit v5 orderbook.50 wire frame.
type Frame struct {
	Topic string    `json:"topic"`
	Type  string    `json:"type"`
	TS    int64     `json:"ts"`
	CTS   int64     `json:"cts"`
	Data  FrameData `json:"data"`
}

// FrameData carries the instrument symbol, sequence counters and both sides
// as [price, size] string pairs.
type FrameData struct {
	Symbol string     `json:"s"`
	U      uint64     `json:"u"`
	Seq    uint64     `json:"seq"`
	B      [][]string `json:"b"`
	A      [][]string `json:"a"`
}

// Event is one recorded stream event: a wire frame or a recorder control.
type Event struct {
	Kind         string
	Frame        Frame
	ReceivedAtMS int64
	Reason       string
	Epoch        string
}

// eventWire is the on-disk line shape: an original Bybit frame plus the
// recorder's receivedAtMs, or a control line with a kind field.
type eventWire struct {
	Kind         *string    `json:"kind"`
	Topic        *string    `json:"topic"`
	Type         *string    `json:"type"`
	TS           *int64     `json:"ts"`
	CTS          *int64     `json:"cts"`
	Data         *FrameData `json:"data"`
	ReceivedAtMS *int64     `json:"receivedAtMs"`
	Reason       *string    `json:"reason"`
	Epoch        *string    `json:"epoch"`
}

// LoadEvents reads one NDJSON replay file. Lines decode without a
// recorder wrapper for frames; control lines carry a kind.
func LoadEvents(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("bybit: open %s: %w", path, err)
	}
	defer f.Close()
	return readEvents(f)
}

func readEvents(r io.Reader) ([]Event, error) {
	br := bufio.NewReader(io.LimitReader(r, maxTotalBytes))
	dec := json.NewDecoder(br)
	var events []Event
	for {
		var w eventWire
		if err := dec.Decode(&w); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("bybit: decode event %d: %w", len(events), err)
		}
		if len(events) >= maxEvents {
			return nil, fmt.Errorf("bybit: event cap %d exceeded", maxEvents)
		}
		ev, err := resolve(w, len(events))
		if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	return events, nil
}

// resolve validates the decoded line shape and converts it to an Event.
func resolve(w eventWire, n int) (Event, error) {
	if w.ReceivedAtMS == nil {
		return Event{}, fmt.Errorf("bybit: event %d: receivedAtMs is required", n)
	}
	if w.Kind != nil {
		switch *w.Kind {
		case KindInterrupt:
			ev := Event{Kind: KindInterrupt, ReceivedAtMS: *w.ReceivedAtMS}
			if w.Reason != nil {
				ev.Reason = *w.Reason
			}
			if w.Epoch != nil {
				ev.Epoch = *w.Epoch
			}
			return ev, nil
		case KindEpoch:
			if w.Epoch == nil || *w.Epoch == "" {
				return Event{}, fmt.Errorf("bybit: event %d: epoch id is required", n)
			}
			return Event{Kind: KindEpoch, Epoch: *w.Epoch, ReceivedAtMS: *w.ReceivedAtMS}, nil
		}
		return Event{}, fmt.Errorf("bybit: event %d: unknown kind %q", n, *w.Kind)
	}
	if w.Topic == nil || w.Type == nil || w.TS == nil || w.CTS == nil || w.Data == nil {
		return Event{}, fmt.Errorf("bybit: event %d: frame requires topic, type, ts and data", n)
	}
	switch *w.Type {
	case KindSnapshot, KindDelta:
	default:
		return Event{}, fmt.Errorf("bybit: event %d: unknown frame type %q", n, *w.Type)
	}
	ev := Event{
		Kind:         *w.Type,
		Frame:        Frame{Topic: *w.Topic, Type: *w.Type, TS: *w.TS, CTS: *w.CTS, Data: *w.Data},
		ReceivedAtMS: *w.ReceivedAtMS,
	}
	if w.Epoch != nil {
		ev.Epoch = *w.Epoch
	}
	return ev, nil
}

// Apply feeds one recorded event into the Book.
func (b *Book) Apply(ev Event) error {
	if ev.Kind != KindEpoch {
		if b.requireEpoch && ev.Epoch == "" {
			err := fmt.Errorf("bybit: event epoch is required after an epoch switch")
			if ev.Kind == KindDelta {
				b.invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
			}
			return err
		}
		if ev.Epoch != "" && ev.Epoch != b.cfg.Epoch {
			if ev.Kind == KindDelta {
				if _, retired := b.retiredEpochs[ev.Epoch]; retired {
					return nil
				}
			}
			err := fmt.Errorf("bybit: event epoch %q does not match current epoch %q", ev.Epoch, b.cfg.Epoch)
			if ev.Kind == KindDelta {
				b.invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
			}
			return err
		}
	}
	switch ev.Kind {
	case KindSnapshot:
		return b.ApplySnapshot(ev.Frame, ev.ReceivedAtMS)
	case KindDelta:
		return b.ApplyDelta(ev.Frame, ev.ReceivedAtMS)
	case KindInterrupt:
		return b.Interrupt(ev.Reason, ev.ReceivedAtMS)
	case KindEpoch:
		return b.NewEpoch(ev.Epoch, ev.ReceivedAtMS)
	}
	return fmt.Errorf("bybit: unknown event kind %q", ev.Kind)
}
