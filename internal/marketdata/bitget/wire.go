package bitget

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Event kinds: the two wire actions and the recorder's control lines.
const (
	KindSnapshot  = "snapshot"
	KindUpdate    = "update"
	KindInterrupt = "interrupt"
	KindEpoch     = "epoch"
)

// maxLineBytes bounds one recorded line.
const maxLineBytes = 1 << 20

// entryWidth is Bitget's [price, size] entry.
const entryWidth = 2

// Event is one decoded recorded line.
type Event struct {
	Kind         string
	Symbol       string
	Bids, Asks   []book.Level
	EventMS      int64
	Pseq, Seq    uint64
	ReceivedAtMS int64
	Epoch        string
	Reason       string
}

// seqNum is a sequence number the venue sends as a JSON number or string.
// It is parsed from its token, so values above 2^53 stay exact.
type seqNum uint64

func (n *seqNum) UnmarshalJSON(raw []byte) error {
	tok := bytes.Trim(raw, `"`)
	v, err := strconv.ParseUint(string(tok), 10, 64)
	if err != nil || strconv.FormatUint(v, 10) != string(tok) {
		return fmt.Errorf("sequence %s is not a canonical unsigned integer", raw)
	}
	*n = seqNum(v)
	return nil
}

// line is the recorded shape: an original Bitget push plus the recorder's
// receivedAtMs (and epoch), or a control line with a kind.
type line struct {
	Kind *string `json:"kind"`
	Arg  *struct {
		InstType string `json:"instType"`
		Topic    string `json:"topic"`
		Symbol   string `json:"symbol"`
	} `json:"arg"`
	Action       *string     `json:"action"`
	Data         []frameData `json:"data"`
	ReceivedAtMS *int64      `json:"receivedAtMs"`
	Epoch        *string     `json:"epoch"`
	Reason       *string     `json:"reason"`
}

type frameData struct {
	A    [][]string `json:"a"`
	B    [][]string `json:"b"`
	TS   *string    `json:"ts"`
	Pseq *seqNum    `json:"pseq"`
	Seq  *seqNum    `json:"seq"`
}

// DecodeLine decodes and validates one recorded line.
func DecodeLine(raw []byte) (Event, error) {
	if len(raw) > maxLineBytes {
		return Event{}, fmt.Errorf("bitget: line of %d bytes exceeds %d", len(raw), maxLineBytes)
	}
	var w line
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, fmt.Errorf("bitget: decode: %w", err)
	}
	if w.ReceivedAtMS == nil {
		return Event{}, fmt.Errorf("bitget: receivedAtMs is required")
	}
	ev := Event{ReceivedAtMS: *w.ReceivedAtMS}
	if w.Epoch != nil {
		ev.Epoch = *w.Epoch
	}
	if w.Kind != nil {
		switch *w.Kind {
		case KindInterrupt:
			ev.Kind = KindInterrupt
			if w.Reason != nil {
				ev.Reason = *w.Reason
			}
			return ev, nil
		case KindEpoch:
			if ev.Epoch == "" {
				return Event{}, fmt.Errorf("bitget: epoch line requires an epoch id")
			}
			ev.Kind = KindEpoch
			return ev, nil
		}
		return Event{}, fmt.Errorf("bitget: unknown kind %q", *w.Kind)
	}
	if w.Arg == nil || w.Action == nil {
		return Event{}, fmt.Errorf("bitget: push requires arg and action")
	}
	if w.Arg.Topic != Topic || w.Arg.InstType != InstType {
		return Event{}, fmt.Errorf("bitget: channel %s/%s is not %s/%s", w.Arg.InstType, w.Arg.Topic, InstType, Topic)
	}
	if *w.Action != KindSnapshot && *w.Action != KindUpdate {
		return Event{}, fmt.Errorf("bitget: unknown action %q", *w.Action)
	}
	if len(w.Data) != 1 {
		return Event{}, fmt.Errorf("bitget: push carries %d data entries, want 1", len(w.Data))
	}
	d := w.Data[0]
	if d.TS == nil || d.Pseq == nil || d.Seq == nil || d.A == nil || d.B == nil {
		return Event{}, fmt.Errorf("bitget: data requires a, b, ts, pseq and seq")
	}
	ts, err := strconv.ParseInt(*d.TS, 10, 64)
	if err != nil || strconv.FormatInt(ts, 10) != *d.TS {
		return Event{}, fmt.Errorf("bitget: ts %q is not a canonical integer", *d.TS)
	}
	snapshot := *w.Action == KindSnapshot
	if ev.Asks, err = l2.Levels(d.A, "asks", entryWidth, snapshot); err != nil {
		return Event{}, fmt.Errorf("bitget: %w", err)
	}
	if ev.Bids, err = l2.Levels(d.B, "bids", entryWidth, snapshot); err != nil {
		return Event{}, fmt.Errorf("bitget: %w", err)
	}
	ev.Kind, ev.Symbol, ev.EventMS = *w.Action, w.Arg.Symbol, ts
	ev.Pseq, ev.Seq = uint64(*d.Pseq), uint64(*d.Seq)
	return ev, nil
}
