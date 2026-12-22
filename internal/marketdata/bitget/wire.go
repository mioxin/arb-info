package bitget

import (
	"bytes"
	"fmt"
	"strconv"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Event kinds: the two wire actions and the recorder's control lines.
const (
	KindSnapshot  = l2.KindSnapshot
	KindUpdate    = l2.KindUpdate
	KindInterrupt = l2.KindInterrupt
	KindEpoch     = l2.KindEpoch
)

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
	l2.Envelope
	Arg *struct {
		InstType string `json:"instType"`
		Topic    string `json:"topic"`
		Symbol   string `json:"symbol"`
	} `json:"arg"`
	Action *string     `json:"action"`
	Data   []frameData `json:"data"`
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
	var w line
	if err := l2.DecodeLine(raw, &w); err != nil {
		return Event{}, fmt.Errorf("bitget: %w", err)
	}
	c, err := w.Control()
	if err != nil {
		return Event{}, fmt.Errorf("bitget: %w", err)
	}
	ev := Event{Kind: c.Kind, Epoch: c.Epoch, Reason: c.Reason, ReceivedAtMS: c.ReceivedAtMS}
	if c.Kind != "" {
		return ev, nil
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

func (ev Event) control() l2.Control {
	return l2.Control{Kind: ev.Kind, Epoch: ev.Epoch, Reason: ev.Reason, ReceivedAtMS: ev.ReceivedAtMS}
}
