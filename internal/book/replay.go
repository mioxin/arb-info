package book

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

// EventKind enumerates the replay stream's control vocabulary. The depth
// payload mirrors the venue's documented wire fields (U, u, E, b, a,
// lastUpdateId) so replay exercises the same decode path as native transport.
const (
	KindSnapshot  = "snapshot"
	KindDelta     = "delta"
	KindInterrupt = "interrupt"
)

// WirePair is one [price, quantity] string pair as carried on the wire.
type WirePair [2]string

// Event is one recorded stream event in NDJSON replay fixtures.
type Event struct {
	Kind         string     `json:"kind"`
	LastUpdateID uint64     `json:"lastUpdateId,omitempty"`
	U            uint64     `json:"U,omitempty"`
	UEnd         uint64     `json:"u,omitempty"`
	E            int64      `json:"E,omitempty"`
	Bids         []WirePair `json:"bids,omitempty"`
	Asks         []WirePair `json:"asks,omitempty"`
	B            []WirePair `json:"b,omitempty"`
	A            []WirePair `json:"a,omitempty"`
	ReceivedAtMS int64      `json:"receivedAtMs"`
	Reason       string     `json:"reason,omitempty"`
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
	return Snapshot{LastUpdateID: e.LastUpdateID, EventTimeMS: e.E, Bids: bids, Asks: asks}, nil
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
	return Delta{StartSeq: e.U, EndSeq: e.UEnd, EventTimeMS: e.E, Bids: bids, Asks: asks}, nil
}

func pairsToLevels(pairs []WirePair) ([]Level, error) {
	levels := make([]Level, 0, len(pairs))
	for _, p := range pairs {
		if len(p) != 2 {
			return nil, fmt.Errorf("book: wire pair has %d fields", len(p))
		}
		levels = append(levels, Level{Price: p[0], Quantity: p[1]})
	}
	return levels, nil
}

// LoadEvents reads an NDJSON fixture, one event per line.
func LoadEvents(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("book: open %s: %w", path, err)
	}
	defer f.Close()
	var events []Event
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		raw := scanner.Bytes()
		if len(raw) == 0 {
			return nil, fmt.Errorf("book: %s:%d: blank line", path, line)
		}
		var e Event
		if err := json.Unmarshal(raw, &e); err != nil {
			return nil, fmt.Errorf("book: %s:%d: %w", path, line, err)
		}
		if e.Kind == "" {
			return nil, fmt.Errorf("book: %s:%d: missing kind", path, line)
		}
		events = append(events, e)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("book: scan %s: %w", path, err)
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("book: %s: no events", path)
	}
	return events, nil
}
