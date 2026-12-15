// Package bookcase replays a hand-authored depth-stream case of a native
// venue format through the archive Reducer seam (the live loop's and
// replay's decode path) and verifies its checkpoints. The Binance cases
// keep their own driver in internal/book.
package bookcase

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// Loader caps keep fixture ingestion bounded.
const (
	maxCaseBytes  = 1 << 20
	maxLineBytes  = 1 << 20
	maxTotalBytes = 64 << 20
)

// Case wires one scenario: the archive format, the stream identity, an
// NDJSON line file relative to the case file, and ordered checkpoints.
type Case struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Format      string            `json:"format"`
	Config      l2.Config         `json:"config"`
	Events      string            `json:"events"`
	Checkpoints []book.Checkpoint `json:"checkpoints"`
}

// Load reads a case and its recorded lines. The events path must stay
// inside the case file's directory.
func Load(path string) (Case, [][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return Case{}, nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCaseBytes+1))
	if err != nil {
		return Case{}, nil, err
	}
	if len(raw) > maxCaseBytes {
		return Case{}, nil, fmt.Errorf("case %s exceeds %d bytes", path, maxCaseBytes)
	}
	var c Case
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Case{}, nil, fmt.Errorf("parse case %s: %w", path, err)
	}
	cfg := c.Config
	switch {
	case c.Name == "" || c.Format == "" || c.Events == "" || len(c.Checkpoints) == 0:
		return Case{}, nil, fmt.Errorf("case %s: name, format, events and checkpoints are required", path)
	case cfg.Mode != "synthetic" || cfg.Venue == "" || cfg.Symbol == "" || cfg.Instrument == "" ||
		cfg.BaseAssetID == "" || cfg.QuoteAssetID == "" || cfg.Epoch == "" || cfg.CatalogVersion < 1 || cfg.MaxAgeMS <= 0:
		return Case{}, nil, fmt.Errorf("case %s: incomplete synthetic stream config", path)
	}
	events := filepath.Clean(c.Events)
	if filepath.IsAbs(events) || strings.HasPrefix(events, "..") {
		return Case{}, nil, fmt.Errorf("case %s: events path %q escapes the case directory", path, c.Events)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return Case{}, nil, err
	}
	defer root.Close()
	ef, err := root.Open(events)
	if err != nil {
		return Case{}, nil, err
	}
	defer ef.Close()
	var lines [][]byte
	sc := bufio.NewScanner(io.LimitReader(ef, maxTotalBytes))
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		lines = append(lines, bytes.Clone(sc.Bytes()))
	}
	if err := sc.Err(); err != nil {
		return Case{}, nil, fmt.Errorf("case %s: read events: %w", path, err)
	}
	return c, lines, nil
}

// Run replays the lines and verifies every checkpoint in order, failing
// on the first line the reducer rejects or the first mismatch.
func Run(c Case, lines [][]byte) ([]book.Observation, error) {
	prev := 0
	for i, cp := range c.Checkpoints {
		if cp.AfterEvent < 1 || cp.AfterEvent > len(lines) || cp.AfterEvent < prev {
			return nil, fmt.Errorf("case %s: checkpoint %d references event %d of %d out of order", c.Name, i+1, cp.AfterEvent, len(lines))
		}
		prev = cp.AfterEvent
	}
	r, err := formats.NewReducer(c.Format, c.Config)
	if err != nil {
		return nil, err
	}
	var out []book.Observation
	captured, ci := int64(0), 0
	for n, line := range lines {
		rec, err := r.Decode(line)
		if err == nil {
			err = r.Apply(rec)
		}
		if err != nil {
			return out, fmt.Errorf("case %s: event %d: %w", c.Name, n+1, err)
		}
		captured = max(captured, rec.AtMS)
		for ci < len(c.Checkpoints) && c.Checkpoints[ci].AfterEvent == n+1 {
			cp := c.Checkpoints[ci]
			if cp.NowMS < captured {
				return out, fmt.Errorf("case %s: checkpoint after event %d decides at %d, before capture time %d", c.Name, n+1, cp.NowMS, captured)
			}
			obs := book.Observation{Case: c.Name, AfterEvent: cp.AfterEvent, NowMS: cp.NowMS}
			obs.Ready, obs.Reason = r.Readiness(cp.NowMS)
			switch {
			case obs.Ready != cp.ExpectReady:
				obs.Diff = fmt.Sprintf("readiness: got %v (%s), want %v (%s)", obs.Ready, obs.Reason, cp.ExpectReady, cp.ExpectReason)
			case !cp.ExpectReady && obs.Reason != cp.ExpectReason:
				obs.Diff = fmt.Sprintf("reason: got %q, want %q", obs.Reason, cp.ExpectReason)
			case len(cp.ExpectState) > 0:
				if diff, ok := book.StateDiff(r.State(), cp.ExpectState); !ok {
					obs.Diff = diff
				}
			}
			obs.Passed = obs.Diff == ""
			out = append(out, obs)
			if !obs.Passed {
				return out, fmt.Errorf("case %s: checkpoint after event %d failed: %s", c.Name, n+1, obs.Diff)
			}
			ci++
		}
	}
	return out, nil
}
