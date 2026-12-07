package book

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Checkpoint verifies the book after the first AfterEvent replay events,
// evaluating readiness at NowMS and comparing the full expected state when
// one is given. Expectations are authored independently of the engine.
type Checkpoint struct {
	AfterEvent   int    `json:"afterEvent"`
	NowMS        int64  `json:"nowMs"`
	ExpectReady  bool   `json:"expectReady"`
	ExpectReason string `json:"expectReason,omitempty"`
	ExpectState  *State `json:"expectState,omitempty"`
}

// Case wires one replay scenario: a config, an NDJSON event file relative to
// the case file, and ordered checkpoints.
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

// Run replays the case's events and verifies every checkpoint in order.
// It fails fast on the first violation, reporting it in the observation.
func Run(c Case, events []Event) ([]Observation, error) {
	b := New(c.Config)
	var observations []Observation
	applied := 0
	ci := 0
	for _, e := range events {
		if err := apply(b, e); err != nil {
			return nil, fmt.Errorf("case %s: event %d (%s): %w", c.Name, applied+1, e.Kind, err)
		}
		applied++
		for ci < len(c.Checkpoints) && c.Checkpoints[ci].AfterEvent == applied {
			obs := verify(b, c.Name, c.Checkpoints[ci])
			observations = append(observations, obs)
			if !obs.Passed {
				return observations, fmt.Errorf("case %s: checkpoint after event %d failed: %s", c.Name, applied, obs.Diff)
			}
			ci++
		}
	}
	for ; ci < len(c.Checkpoints); ci++ {
		obs := verify(b, c.Name, c.Checkpoints[ci])
		observations = append(observations, obs)
		if !obs.Passed {
			return observations, fmt.Errorf("case %s: trailing checkpoint %d failed: %s", c.Name, ci+1, obs.Diff)
		}
	}
	return observations, nil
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
		return b.Interrupt(e.Reason, e.ReceivedAtMS)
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
	if cp.ExpectState != nil {
		got := b.State()
		if diff, ok := stateDiff(got, *cp.ExpectState); !ok {
			obs.Diff = diff
			return obs
		}
	}
	obs.Passed = true
	return obs
}

// stateDiff compares two states field by field, returning a precise diff.
func stateDiff(got, want State) (string, bool) {
	if got.Quality != want.Quality {
		return fmt.Sprintf("quality: got %q, want %q", got.Quality, want.Quality), false
	}
	if got.BookVersion != want.BookVersion {
		return fmt.Sprintf("book_version: got %d, want %d", got.BookVersion, want.BookVersion), false
	}
	if got.Reason != want.Reason {
		return fmt.Sprintf("reason: got %q, want %q", got.Reason, want.Reason), false
	}
	for _, side := range []struct {
		name      string
		got, want []Level
	}{
		{"bids", got.Bids, want.Bids},
		{"asks", got.Asks, want.Asks},
	} {
		if len(side.got) != len(side.want) {
			return fmt.Sprintf("%s: got %d levels, want %d", side.name, len(side.got), len(side.want)), false
		}
		for i := range side.want {
			if side.got[i] != side.want[i] {
				return fmt.Sprintf("%s[%d]: got %s/%s, want %s/%s", side.name, i,
					side.got[i].Price, side.got[i].Quantity, side.want[i].Price, side.want[i].Quantity), false
			}
		}
	}
	if got.Quality == QualityReady {
		if got.SourceTimeMS != want.SourceTimeMS {
			return fmt.Sprintf("source_time_ms: got %d, want %d", got.SourceTimeMS, want.SourceTimeMS), false
		}
		if got.ReceivedAtMS != want.ReceivedAtMS {
			return fmt.Sprintf("received_at_ms: got %d, want %d", got.ReceivedAtMS, want.ReceivedAtMS), false
		}
		if fmt.Sprint(got.SourceSequence) != fmt.Sprint(want.SourceSequence) {
			return fmt.Sprintf("source_sequence: got %v, want %v", got.SourceSequence, want.SourceSequence), false
		}
	}
	return "", true
}

// LoadCase reads a case file and its referenced event fixture. The events
// path resolves relative to the case file's directory.
func LoadCase(path string) (Case, []Event, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Case{}, nil, fmt.Errorf("book: read case %s: %w", path, err)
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
	dir := filepath.Dir(path)
	events, err := LoadEvents(dir + "/" + c.Events)
	if err != nil {
		return Case{}, nil, err
	}
	if len(c.Checkpoints) == 0 {
		return Case{}, nil, fmt.Errorf("book: case %s: no checkpoints", path)
	}
	return c, events, nil
}
