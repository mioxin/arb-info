package book

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// EventKind enumerates the replay stream's control vocabulary. Depth
// payloads keep the venue's documented wire fields (U, u, E, b, a,
// lastUpdateId) so replay exercises the same decode path as native
// transport: an original Binance frame decodes without a recorder envelope.
const (
	KindSnapshot  = "snapshot"
	KindDelta     = "delta"
	KindInterrupt = "interrupt"
	KindEpoch     = "epoch"
)

// Loader caps keep fixture ingestion bounded: no line, event or byte count
// can grow without limit.
const (
	maxLineBytes  = 1 << 20
	maxTotalBytes = 64 << 20
	maxEvents     = 1 << 20
)

// Event is one recorded stream event in NDJSON replay fixtures. B, A,
// Bids and Asks hold [price, quantity] string pairs.
type Event struct {
	Kind         string
	Epoch        string
	LastUpdateID uint64
	U            uint64
	UEnd         uint64
	E            int64
	Bids         [][]string
	Asks         [][]string
	B            [][]string
	A            [][]string
	ReceivedAtMS int64
	Reason       string
}

type eventWire struct {
	Kind     *string     `json:"kind"`
	MsgType  *string     `json:"e"`
	U        *uint64     `json:"U"`
	UEnd     *uint64     `json:"u"`
	E        *int64      `json:"E"`
	UpdateID *uint64     `json:"lastUpdateId"`
	Bids     *[][]string `json:"bids"`
	Asks     *[][]string `json:"asks"`
	B        *[][]string `json:"b"`
	A        *[][]string `json:"a"`
	Epoch    *string     `json:"epoch"`
	At       *int64      `json:"receivedAtMs"`
	Reason   *string     `json:"reason"`
}

// UnmarshalJSON accepts both the recorder envelope (explicit kind) and
// original venue frames: a Binance depthUpdate message or a REST depth
// snapshot response. Required fields are checked per kind so a missing
// sequence cannot silently decode as zero.
func (e *Event) UnmarshalJSON(raw []byte) error {
	var w eventWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	if w.At == nil {
		return fmt.Errorf("book: event missing receivedAtMs")
	}
	for name, pairs := range map[string]*[][]string{"bids": w.Bids, "asks": w.Asks, "b": w.B, "a": w.A} {
		if err := checkPairs(name, pairs); err != nil {
			return err
		}
	}
	e.ReceivedAtMS = *w.At
	kind := ""
	switch {
	case w.Kind != nil:
		kind = *w.Kind
	case w.MsgType != nil && *w.MsgType == "depthUpdate":
		kind = KindDelta
	case w.UpdateID != nil:
		kind = KindSnapshot
	default:
		return fmt.Errorf("book: cannot infer event kind")
	}
	switch kind {
	case KindInterrupt:
		e.Kind = KindInterrupt
		if w.Reason != nil {
			e.Reason = *w.Reason
		}
		if w.Epoch != nil {
			e.Epoch = *w.Epoch
		}
		return nil
	case KindEpoch:
		if w.Reason == nil {
			return fmt.Errorf("book: epoch event missing the generation id")
		}
		e.Kind = KindEpoch
		e.Reason = *w.Reason
		return nil
	case KindSnapshot:
		if w.UpdateID == nil || w.Bids == nil || w.Asks == nil {
			return fmt.Errorf("book: snapshot missing lastUpdateId, bids or asks")
		}
		e.Kind = KindSnapshot
		if w.Epoch != nil {
			e.Epoch = *w.Epoch
		}
		e.LastUpdateID = *w.UpdateID
		e.Bids, e.Asks = *w.Bids, *w.Asks
		if w.E != nil {
			e.E = *w.E
		}
		return nil
	case KindDelta:
		if w.U == nil || w.UEnd == nil || w.E == nil {
			return fmt.Errorf("book: depthUpdate missing U, u or E")
		}
		if w.B == nil || w.A == nil {
			return fmt.Errorf("book: depthUpdate missing the b or a side array")
		}
		e.Kind = KindDelta
		if w.Epoch != nil {
			e.Epoch = *w.Epoch
		}
		e.U, e.UEnd, e.E = *w.U, *w.UEnd, *w.E
		if w.B != nil {
			e.B = *w.B
		}
		if w.A != nil {
			e.A = *w.A
		}
		return nil
	default:
		return fmt.Errorf("book: unknown event kind %q", kind)
	}
}

func checkPairs(name string, pairs *[][]string) error {
	if pairs == nil {
		return nil
	}
	for _, p := range *pairs {
		if len(p) != 2 {
			return fmt.Errorf("book: %s pair has %d fields, want 2", name, len(p))
		}
	}
	return nil
}

// Snapshot converts the recorded event into the engine's snapshot input.
func (e Event) Snapshot() (Snapshot, error) {
	if e.Kind != KindSnapshot {
		return Snapshot{}, fmt.Errorf("book: event is not a snapshot")
	}
	bids, err := pairsToLevels(e.Bids)
	if err != nil {
		return Snapshot{}, err
	}
	asks, err := pairsToLevels(e.Asks)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Epoch: e.Epoch, LastUpdateID: e.LastUpdateID, EventTimeMS: e.E, Bids: bids, Asks: asks}, nil
}

// Delta converts the recorded event into the engine's delta input.
func (e Event) Delta() (Delta, error) {
	if e.Kind != KindDelta {
		return Delta{}, fmt.Errorf("book: event is not a delta")
	}
	bids, err := pairsToLevels(e.B)
	if err != nil {
		return Delta{}, err
	}
	asks, err := pairsToLevels(e.A)
	if err != nil {
		return Delta{}, err
	}
	return Delta{Epoch: e.Epoch, StartSeq: e.U, EndSeq: e.UEnd, EventTimeMS: e.E, Bids: bids, Asks: asks}, nil
}

func pairsToLevels(pairs [][]string) ([]Level, error) {
	levels := make([]Level, 0, len(pairs))
	for _, p := range pairs {
		if len(p) != 2 {
			return nil, fmt.Errorf("book: wire pair has %d fields, want 2", len(p))
		}
		levels = append(levels, Level{Price: p[0], Quantity: p[1]})
	}
	return levels, nil
}

// LoadEventsAt reads a fixture confined to a case directory root, so no
// path or symlink can escape it. Line, byte and event counts stay bounded.
func LoadEventsAt(root *os.Root, name string) ([]Event, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("book: open %s: %w", name, err)
	}
	defer f.Close()
	return scanEvents(f, name)
}

// LoadEvents reads an NDJSON fixture by path. Prefer LoadEventsAt for
// untrusted case files.
func LoadEvents(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("book: open %s: %w", path, err)
	}
	defer f.Close()
	return scanEvents(f, path)
}

func scanEvents(f io.Reader, name string) ([]Event, error) {
	var events []Event
	var total int
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	line := 0
	for scanner.Scan() {
		line++
		raw := scanner.Bytes()
		if len(raw) == 0 {
			return nil, fmt.Errorf("book: %s:%d: blank line", name, line)
		}
		total += len(raw)
		if total > maxTotalBytes {
			return nil, fmt.Errorf("book: %s: exceeds %d byte fixture cap", name, maxTotalBytes)
		}
		var e Event
		if err := json.Unmarshal(raw, &e); err != nil {
			return nil, fmt.Errorf("book: %s:%d: %w", name, line, err)
		}
		events = append(events, e)
		if len(events) > maxEvents {
			return nil, fmt.Errorf("book: %s: exceeds %d event cap", name, maxEvents)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("book: scan %s: %w", name, err)
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("book: %s: no events", name)
	}
	return events, nil
}
