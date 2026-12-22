package bybit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Loader caps keep fixture ingestion bounded: neither the event nor the byte
// count can grow without limit.
const (
	maxTotalBytes = 64 << 20
	maxEvents     = 1 << 20
)

// Event kinds: the two wire frame types (Bybit calls its update a delta) and
// the recorder's control lines. Depth payloads keep the venue's documented
// wire fields (topic, type, ts, cts, data with s/u/seq/b/a) so replay
// exercises the same decode path as native transport.
const (
	KindSnapshot  = l2.KindSnapshot
	KindDelta     = "delta"
	KindInterrupt = l2.KindInterrupt
	KindEpoch     = l2.KindEpoch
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
	l2.Envelope
	Topic *string    `json:"topic"`
	Type  *string    `json:"type"`
	TS    *int64     `json:"ts"`
	CTS   *int64     `json:"cts"`
	Data  *FrameData `json:"data"`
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
	c, err := w.Control()
	if err != nil {
		return Event{}, fmt.Errorf("bybit: event %d: %w", n, err)
	}
	ev := Event{Kind: c.Kind, Epoch: c.Epoch, Reason: c.Reason, ReceivedAtMS: c.ReceivedAtMS}
	if c.Kind != "" {
		return ev, nil
	}
	if w.Topic == nil || w.Type == nil || w.TS == nil || w.CTS == nil || w.Data == nil {
		return Event{}, fmt.Errorf("bybit: event %d: frame requires topic, type, ts and data", n)
	}
	switch *w.Type {
	case KindSnapshot, KindDelta:
	default:
		return Event{}, fmt.Errorf("bybit: event %d: unknown frame type %q", n, *w.Type)
	}
	ev.Kind = *w.Type
	ev.Frame = Frame{Topic: *w.Topic, Type: *w.Type, TS: *w.TS, CTS: *w.CTS, Data: *w.Data}
	return ev, nil
}

// Apply feeds one recorded event into the Book. It does not use l2's Admit:
// a retired epoch's snapshot or interrupt is an error here, only its delta is
// skipped, and invalidation follows Bybit's recovery cutoff.
func (b *Book) Apply(ev Event) error {
	if ev.Kind != KindEpoch {
		skip, err := b.core.Owned(ev.Epoch)
		if skip {
			if ev.Kind == KindDelta {
				return nil
			}
			return fmt.Errorf("bybit: event epoch %q does not match current epoch %q", ev.Epoch, b.Epoch())
		}
		if err != nil {
			if ev.Kind == KindDelta {
				b.invalidate(book.ReasonInvalidBook, ev.ReceivedAtMS)
			}
			return fmt.Errorf("bybit: %w", err)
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
