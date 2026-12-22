package okx

import (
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

// entryWidth is OKX's [price, size, deprecated "0", order count] entry.
const entryWidth = 4

// Event is one decoded recorded line.
type Event struct {
	Kind         string
	InstID       string
	Bids, Asks   []book.Level
	EventMS      int64
	PrevSeq      int64
	Seq          int64
	ReceivedAtMS int64
	Epoch        string
	Reason       string
}

// line is the recorded shape: an original OKX push plus the recorder's
// receivedAtMs (and epoch), or a control line with a kind.
type line struct {
	l2.Envelope
	Arg *struct {
		Channel string `json:"channel"`
		InstID  string `json:"instId"`
	} `json:"arg"`
	Action *string     `json:"action"`
	Data   []frameData `json:"data"`
}

type frameData struct {
	Asks      [][]string `json:"asks"`
	Bids      [][]string `json:"bids"`
	TS        *string    `json:"ts"`
	PrevSeqID *int64     `json:"prevSeqId"`
	SeqID     *int64     `json:"seqId"`
}

// DecodeLine decodes and validates one recorded line.
func DecodeLine(raw []byte) (Event, error) {
	var w line
	if err := l2.DecodeLine(raw, &w); err != nil {
		return Event{}, fmt.Errorf("okx: %w", err)
	}
	c, err := w.Control()
	if err != nil {
		return Event{}, fmt.Errorf("okx: %w", err)
	}
	ev := Event{Kind: c.Kind, Epoch: c.Epoch, Reason: c.Reason, ReceivedAtMS: c.ReceivedAtMS}
	if c.Kind != "" {
		return ev, nil
	}
	if w.Arg == nil || w.Action == nil {
		return Event{}, fmt.Errorf("okx: push requires arg and action")
	}
	if w.Arg.Channel != Channel {
		return Event{}, fmt.Errorf("okx: channel %q is not %q", w.Arg.Channel, Channel)
	}
	if *w.Action != KindSnapshot && *w.Action != KindUpdate {
		return Event{}, fmt.Errorf("okx: unknown action %q", *w.Action)
	}
	if len(w.Data) != 1 {
		return Event{}, fmt.Errorf("okx: push carries %d data entries, want 1", len(w.Data))
	}
	d := w.Data[0]
	if d.TS == nil || d.PrevSeqID == nil || d.SeqID == nil || d.Asks == nil || d.Bids == nil {
		return Event{}, fmt.Errorf("okx: data requires asks, bids, ts, prevSeqId and seqId")
	}
	ts, err := strconv.ParseInt(*d.TS, 10, 64)
	if err != nil || strconv.FormatInt(ts, 10) != *d.TS {
		return Event{}, fmt.Errorf("okx: ts %q is not a canonical integer", *d.TS)
	}
	// seqId is carried on as a string (source_sequence) and an unsigned
	// manifest counter, so the JSON-safe counter limit does not apply:
	// the decoder's int64 is the bound. checksum is deprecated (always 0)
	// and not read.
	if *d.SeqID < 0 || *d.PrevSeqID < -1 {
		return Event{}, fmt.Errorf("okx: sequence %d/%d outside range", *d.PrevSeqID, *d.SeqID)
	}
	snapshot := *w.Action == KindSnapshot
	if ev.Asks, err = l2.Levels(d.Asks, "asks", entryWidth, snapshot); err != nil {
		return Event{}, fmt.Errorf("okx: %w", err)
	}
	if ev.Bids, err = l2.Levels(d.Bids, "bids", entryWidth, snapshot); err != nil {
		return Event{}, fmt.Errorf("okx: %w", err)
	}
	ev.Kind, ev.InstID, ev.EventMS = *w.Action, w.Arg.InstID, ts
	ev.PrevSeq, ev.Seq = *d.PrevSeqID, *d.SeqID
	return ev, nil
}

func (ev Event) control() l2.Control {
	return l2.Control{Kind: ev.Kind, Epoch: ev.Epoch, Reason: ev.Reason, ReceivedAtMS: ev.ReceivedAtMS}
}
