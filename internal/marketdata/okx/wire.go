package okx

import (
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
	Kind *string `json:"kind"`
	Arg  *struct {
		Channel string `json:"channel"`
		InstID  string `json:"instId"`
	} `json:"arg"`
	Action       *string     `json:"action"`
	Data         []frameData `json:"data"`
	ReceivedAtMS *int64      `json:"receivedAtMs"`
	Epoch        *string     `json:"epoch"`
	Reason       *string     `json:"reason"`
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
	if len(raw) > maxLineBytes {
		return Event{}, fmt.Errorf("okx: line of %d bytes exceeds %d", len(raw), maxLineBytes)
	}
	var w line
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, fmt.Errorf("okx: decode: %w", err)
	}
	if w.ReceivedAtMS == nil {
		return Event{}, fmt.Errorf("okx: receivedAtMs is required")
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
				return Event{}, fmt.Errorf("okx: epoch line requires an epoch id")
			}
			ev.Kind = KindEpoch
			return ev, nil
		}
		return Event{}, fmt.Errorf("okx: unknown kind %q", *w.Kind)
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
