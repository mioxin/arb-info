package book

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// maxCaseBytes bounds the case document itself, matching the loader caps.
const maxCaseBytes = 1 << 20

// decodeExact keeps JSON numbers as their original tokens so an expectation
// of 4.0000000000000001 can never match an emitted 4. A non-object payload
// returns the decode error instead of an empty map.
func decodeExact(raw []byte) (map[string]any, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("expected a JSON object, got null")
	}
	return m, nil
}

// Checkpoint verifies the book after the first AfterEvent replay events,
// evaluating readiness at NowMS and comparing the complete serialized
// book.state.v1 payload. Expectations are authored independently of the
// engine; AfterEvent must reference a real event position in 1..len(events).
type Checkpoint struct {
	AfterEvent   int             `json:"afterEvent"`
	NowMS        int64           `json:"nowMs"`
	ExpectReady  bool            `json:"expectReady"`
	ExpectReason string          `json:"expectReason,omitempty"`
	ExpectState  json.RawMessage `json:"expectState,omitempty"`
}

// Case wires one replay scenario: a config, an NDJSON event file relative to
// the case file's directory, and ordered checkpoints.
type Case struct {
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Config      Config       `json:"config"`
	Events      string       `json:"events"`
	Checkpoints []Checkpoint `json:"checkpoints"`
}

// Observation is one checkpoint outcome for the acceptance report.
type Observation struct {
	Case       string `json:"case"`
	AfterEvent int    `json:"afterEvent"`
	NowMS      int64  `json:"nowMs"`
	Passed     bool   `json:"passed"`
	Ready      bool   `json:"ready"`
	Reason     string `json:"reason,omitempty"`
	Diff       string `json:"diff,omitempty"`
}

// Run replays the case's events and verifies every checkpoint in order,
// failing fast on the first violation and rejecting checkpoint positions
// that do not reference a real event.
func Run(c Case, events []Event) ([]Observation, error) {
	if err := validateCheckpoints(c, len(events)); err != nil {
		return nil, err
	}
	b := New(c.Config)
	var observations []Observation
	applied := 0
	captured := int64(0)
	ci := 0
	for _, e := range events {
		if err := apply(b, e); err != nil {
			return nil, fmt.Errorf("case %s: event %d (%s): %w", c.Name, applied+1, e.Kind, err)
		}
		applied++
		if e.ReceivedAtMS > captured {
			captured = e.ReceivedAtMS
		}
		for ci < len(c.Checkpoints) && c.Checkpoints[ci].AfterEvent == applied {
			if c.Checkpoints[ci].NowMS < captured {
				return observations, fmt.Errorf("case %s: checkpoint after event %d decides at %d, before the applied events were captured at %d", c.Name, applied, c.Checkpoints[ci].NowMS, captured)
			}
			obs := verify(b, c.Name, c.Checkpoints[ci])
			observations = append(observations, obs)
			if !obs.Passed {
				return observations, fmt.Errorf("case %s: checkpoint after event %d failed: %s", c.Name, applied, obs.Diff)
			}
			ci++
		}
	}
	return observations, nil
}

// validateConfig rejects a stream configuration that could not produce a
// schema-valid book.state.v1: identity fields, the mode enum, a positive
// catalog revision and positive limits are required at ingestion.
func validateConfig(c Case) error {
	cfg := c.Config
	switch {
	case cfg.Mode != "synthetic" && cfg.Mode != "live":
		return fmt.Errorf("book: case %s: mode %q must be synthetic or live", c.Name, cfg.Mode)
	case cfg.Venue == "" || cfg.Instrument == "" || cfg.BaseAssetID == "" || cfg.QuoteAssetID == "" || cfg.Epoch == "":
		return fmt.Errorf("book: case %s: venue, instrument, assets and epoch are required", c.Name)
	case cfg.CatalogVersion < 1 || cfg.CatalogVersion > maxCounter:
		return fmt.Errorf("book: case %s: catalog_version %d is outside the contract counter range", c.Name, cfg.CatalogVersion)
	case cfg.MaxAgeMS <= 0:
		return fmt.Errorf("book: case %s: max_age_ms must be positive", c.Name)
	case cfg.BufferLimit < 1:
		return fmt.Errorf("book: case %s: buffer_limit must be >= 1", c.Name)
	}
	return nil
}

func validateCheckpoints(c Case, eventCount int) error {
	prev := 0
	for i, cp := range c.Checkpoints {
		if cp.AfterEvent < 1 || cp.AfterEvent > eventCount {
			return fmt.Errorf("case %s: checkpoint %d references event %d of %d", c.Name, i+1, cp.AfterEvent, eventCount)
		}
		if cp.AfterEvent < prev {
			return fmt.Errorf("case %s: checkpoint %d is out of order at event %d", c.Name, i+1, cp.AfterEvent)
		}
		prev = cp.AfterEvent
	}
	return nil
}

func apply(b *Book, e Event) error {
	switch e.Kind {
	case KindSnapshot:
		s, err := e.Snapshot()
		if err != nil {
			return err
		}
		return b.ApplySnapshot(s, e.ReceivedAtMS)
	case KindDelta:
		d, err := e.Delta()
		if err != nil {
			return err
		}
		return b.ApplyDelta(d, e.ReceivedAtMS)
	case KindInterrupt:
		return b.Interrupt(e.Epoch, e.Reason)
	case KindEpoch:
		return b.NewEpoch(e.Reason)
	default:
		return fmt.Errorf("book: unknown event kind %q", e.Kind)
	}
}

func verify(b *Book, name string, cp Checkpoint) Observation {
	obs := Observation{Case: name, AfterEvent: cp.AfterEvent, NowMS: cp.NowMS}
	ready, reason := b.Readiness(cp.NowMS)
	obs.Ready = ready
	obs.Reason = reason
	if ready != cp.ExpectReady {
		obs.Diff = fmt.Sprintf("readiness: got %v (%s), want %v (%s)", ready, reason, cp.ExpectReady, cp.ExpectReason)
		return obs
	}
	if !cp.ExpectReady && reason != cp.ExpectReason {
		obs.Diff = fmt.Sprintf("reason: got %q, want %q", reason, cp.ExpectReason)
		return obs
	}
	if len(cp.ExpectState) == 0 {
		obs.Passed = true
		return obs
	}
	diff, ok := stateDiff(b.State(), cp.ExpectState)
	if !ok {
		obs.Diff = diff
		return obs
	}
	obs.Passed = true
	return obs
}

// stateDiff compares the complete serialized engine payload against the raw
// expected JSON so identity fields, null versus empty arrays and absent
// versus present members all count, without re-marshaling the expectation
// through the producer's own type.
func stateDiff(got State, wantRaw json.RawMessage) (string, bool) {
	gotJSON, err := json.Marshal(got)
	if err != nil {
		return fmt.Sprintf("marshal got: %v", err), false
	}
	gotMap, err := decodeExact(gotJSON)
	if err != nil {
		return fmt.Sprintf("decode emitted state: %v", err), false
	}
	wantMap, err := decodeExact(wantRaw)
	if err != nil {
		return fmt.Sprintf("expected an object: %v", err), false
	}
	gotCanonical, _ := json.Marshal(gotMap)
	wantCanonical, _ := json.Marshal(wantMap)
	if string(gotCanonical) == string(wantCanonical) {
		return "", true
	}
	keys := make([]string, 0, len(gotMap)+len(wantMap))
	seen := map[string]bool{}
	for k := range gotMap {
		keys = append(keys, k)
		seen[k] = true
	}
	for k := range wantMap {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		g, gok := gotMap[k]
		w, wok := wantMap[k]
		if !gok || !wok || fmt.Sprint(g) != fmt.Sprint(w) {
			return fmt.Sprintf("%s: got %s, want %s", k, presence(g, gok), presence(w, wok)), false
		}
	}
	return "payloads differ byte-wise", false
}

func presence(v any, present bool) string {
	if !present {
		return "<absent>"
	}
	return fmt.Sprint(v)
}

// LoadCase reads a case file and its referenced event fixture. The events
// path must stay inside the case file's directory.
func LoadCase(path string) (Case, []Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return Case{}, nil, fmt.Errorf("book: open case %s: %w", path, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCaseBytes+1))
	if err != nil {
		return Case{}, nil, fmt.Errorf("book: read case %s: %w", path, err)
	}
	if len(raw) > maxCaseBytes {
		return Case{}, nil, fmt.Errorf("book: case %s: exceeds %d byte cap", path, maxCaseBytes)
	}
	var c Case
	if err := json.Unmarshal(raw, &c); err != nil {
		return Case{}, nil, fmt.Errorf("book: parse case %s: %w", path, err)
	}
	if c.Name == "" {
		return Case{}, nil, fmt.Errorf("book: case %s: missing name", path)
	}
	if c.Events == "" {
		return Case{}, nil, fmt.Errorf("book: case %s: missing events path", path)
	}
	if len(c.Checkpoints) == 0 {
		return Case{}, nil, fmt.Errorf("book: case %s: no checkpoints", path)
	}
	if err := validateConfig(c); err != nil {
		return Case{}, nil, err
	}
	eventsPath := filepath.Clean(c.Events)
	if filepath.IsAbs(eventsPath) || strings.HasPrefix(eventsPath, "..") {
		return Case{}, nil, fmt.Errorf("book: case %s: events path %q escapes the case directory", path, c.Events)
	}
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Case{}, nil, fmt.Errorf("book: open case dir %s: %w", dir, err)
	}
	defer root.Close()
	events, err := LoadEventsAt(root, eventsPath)
	if err != nil {
		return Case{}, nil, err
	}
	return c, events, nil
}
