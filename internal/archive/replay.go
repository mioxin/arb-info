package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

// Retention is how long L2 segments are kept (spec §4.3).
const Retention = 24 * time.Hour

// Reasons a replay is not exact.
const (
	ReasonRetention         = "retention"
	ReasonMissingSegment    = "missing_segment"
	ReasonCorruptSegment    = "corrupt_segment"
	ReasonUnsupportedFormat = "unsupported_format"
	ReasonArchiveGap        = "archive_gap"
)

// lateWindow bounds how far after T a manifest can carry an incomplete
// interval covering T (a late record lands in the next segment or two).
const lateWindow = 10 * time.Minute

// resumeProbe bounds how many later segments are fetched to find the next
// intact checkpoint.
const resumeProbe = 16

// Result is the outcome of a point-in-time replay.
type Result struct {
	Market   Market      `json:"market"`
	AtMS     int64       `json:"at_ms"`
	Exact    bool        `json:"exact"`
	Reason   string      `json:"reason,omitempty"`
	Detail   string      `json:"detail,omitempty"`
	Segment  string      `json:"segment,omitempty"`
	Applied  int         `json:"applied_records,omitempty"`
	Rejected int         `json:"rejected_records,omitempty"`
	State    *book.State `json:"state,omitempty"`
	Ready    bool        `json:"ready"`
	// ReadyReason is the readiness reason at T when the book is not ready.
	ReadyReason string `json:"ready_reason,omitempty"`
	// ResumeAtMS is where exact replay resumes when this one is not exact.
	ResumeAtMS int64 `json:"resume_at_ms,omitempty"`
}

// entry is one listed segment: its keys and, once read, its manifest.
type entry struct {
	segment  string
	openMS   int64
	manifest *Manifest
	// bad is set when the manifest exists but cannot be parsed.
	bad bool
}

// Replay rebuilds the market's book as of atMS (all records with
// receivedAtMs <= atMS applied) from the segment that covers atMS.
func Replay(ctx context.Context, store Store, fs Formats, m Market, atMS, nowMS int64) (Result, error) {
	res := Result{Market: m, AtMS: atMS}
	entries, err := listEntries(ctx, store, m)
	if err != nil {
		return res, err
	}
	// Manifests are read only near T: the covering candidate, its
	// neighbours and the short window where a late-record interval for T
	// can be carried.
	lo := atMS - lateWindow.Milliseconds()
	hi := atMS + lateWindow.Milliseconds()
	before := sort.Search(len(entries), func(i int) bool { return entries[i].openMS > atMS }) - 1
	for i := range entries {
		near := i == before || i == before+1 || (entries[i].openMS >= lo && entries[i].openMS <= hi)
		if near {
			if err := readManifest(ctx, store, &entries[i]); err != nil {
				return res, err
			}
		}
	}
	// The covering segment is the last one opened at or before T; the
	// index chain decides between a missing segment and an archive gap.
	if before < 0 {
		return notExact(ctx, store, fs, res, entries, atMS, absentReason(atMS, nowMS, ReasonArchiveGap), "no segment opens at or before T")
	}
	cover := entries[before]
	if cover.bad {
		return notExact(ctx, store, fs, res, entries, atMS, ReasonCorruptSegment, "manifest does not parse")
	}
	if cover.manifest == nil {
		return notExact(ctx, store, fs, res, entries, atMS, ReasonMissingSegment, "segment object has no manifest")
	}
	mf := cover.manifest
	if atMS >= mf.CloseMS {
		reason, detail := ReasonArchiveGap, "T is past the segment's coverage"
		if before+1 < len(entries) {
			if next := entries[before+1].manifest; next != nil && next.RunID == mf.RunID && next.Index > mf.Index+1 {
				reason, detail = ReasonMissingSegment, fmt.Sprintf("indexes %d..%d of run %s are missing", mf.Index+1, next.Index-1, mf.RunID)
			}
		}
		return notExact(ctx, store, fs, res, entries, atMS, absentReason(atMS, nowMS, reason), detail)
	}
	// T lies in a written segment; a record stamped inside it may still
	// have reached the archive only in a later segment (a late record),
	// which later manifests report as an incomplete interval.
	for _, e := range entries {
		if e.manifest == nil {
			continue
		}
		for _, iv := range e.manifest.Incomplete {
			if iv.FromMS <= atMS && atMS < iv.ToMS {
				return notExact(ctx, store, fs, res, entries, atMS, ReasonArchiveGap,
					fmt.Sprintf("interval [%d,%d) reported incomplete by %s", iv.FromMS, iv.ToMS, e.segment))
			}
		}
	}
	res.Segment = cover.segment
	return replaySegment(ctx, store, fs, res, entries, *mf, atMS)
}

// ReplaySegment applies a whole segment from its checkpoint and returns the
// reducer's saved state after its last record, used to prove that adjacent
// checkpoints agree.
func ReplaySegment(ctx context.Context, store Store, fs Formats, segment string) (Saved, error) {
	r, lines, err := loadKey(ctx, store, fs, segment)
	if err != nil {
		return Saved{}, err
	}
	for _, line := range lines {
		_ = applyLine(r, line)
	}
	return r.Save(), nil
}

// Checkpoint returns the saved state a segment starts from.
func Checkpoint(ctx context.Context, store Store, fs Formats, segment string) (Saved, error) {
	r, _, err := loadKey(ctx, store, fs, segment)
	if err != nil {
		return Saved{}, err
	}
	return r.Save(), nil
}

// loadKey reads, verifies and restores a segment named by its key.
func loadKey(ctx context.Context, store Store, fs Formats, segment string) (Reducer, [][]byte, error) {
	e := entry{segment: segment}
	if err := readManifest(ctx, store, &e); err != nil {
		return nil, nil, err
	}
	switch {
	case e.bad:
		return nil, nil, fmt.Errorf("%w: manifest of %s", errCorrupt, segment)
	case e.manifest == nil:
		return nil, nil, fmt.Errorf("manifest of %s: %w", segment, ErrNotFound)
	}
	return load(ctx, store, fs, *e.manifest)
}

// ListManifests returns the market's readable manifests in key order.
func ListManifests(ctx context.Context, store Store, m Market) ([]Manifest, error) {
	entries, err := listEntries(ctx, store, m)
	if err != nil {
		return nil, err
	}
	var out []Manifest
	for i := range entries {
		if err := readManifest(ctx, store, &entries[i]); err != nil {
			return nil, err
		}
		if entries[i].manifest != nil {
			out = append(out, *entries[i].manifest)
		}
	}
	return out, nil
}

func replaySegment(ctx context.Context, store Store, fs Formats, res Result, entries []entry, mf Manifest, atMS int64) (Result, error) {
	r, lines, err := load(ctx, store, fs, mf)
	if err != nil {
		reason, ok := loadReason(err)
		if !ok {
			return res, err
		}
		res.Segment = ""
		return notExact(ctx, store, fs, res, entries, atMS, reason, err.Error())
	}
	for _, line := range lines {
		// The live loop's rule: a line that does not decode moves no
		// clock and leaves the book unchanged; a decoded one past T ends
		// the prefix.
		rec, err := r.Decode(line)
		if err == nil && rec.AtMS > atMS {
			break
		}
		if err == nil {
			err = r.Apply(rec)
		}
		if err != nil {
			res.Rejected++
		}
		res.Applied++
	}
	st := r.State()
	res.Exact = true
	res.State = &st
	res.Ready, res.ReadyReason = r.Readiness(atMS)
	return res, nil
}

// applyLine is the live market loop's rule: a line that does not decode
// or that the reducer rejects leaves the book unchanged.
func applyLine(r Reducer, line []byte) error {
	rec, err := r.Decode(line)
	if err != nil {
		return err
	}
	return r.Apply(rec)
}

func load(ctx context.Context, store Store, fs Formats, mf Manifest) (Reducer, [][]byte, error) {
	if _, ok := fs[mf.Format]; !ok {
		return nil, nil, fmt.Errorf("%w: %q", errFormat, mf.Format)
	}
	blob, err := store.Get(ctx, mf.SegmentKey())
	if err != nil {
		return nil, nil, err
	}
	head, lines, err := decodeSegment(mf, blob)
	if err != nil {
		return nil, nil, err
	}
	r, err := fs.restore(head.Format, head.Checkpoint)
	if err != nil {
		return nil, nil, err
	}
	return r, lines, nil
}

func loadReason(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrNotFound):
		return ReasonMissingSegment, true
	case errors.Is(err, errFormat):
		return ReasonUnsupportedFormat, true
	case errors.Is(err, errCorrupt):
		return ReasonCorruptSegment, true
	}
	return "", false
}

func absentReason(atMS, nowMS int64, otherwise string) string {
	if atMS < nowMS-Retention.Milliseconds() {
		return ReasonRetention
	}
	return otherwise
}

// notExact fills a non-exact result and finds where exact replay resumes:
// the first later segment whose object verifies against its manifest.
func notExact(ctx context.Context, store Store, fs Formats, res Result, entries []entry, atMS int64, reason, detail string) (Result, error) {
	res.Exact, res.Reason, res.Detail = false, reason, detail
	probed := 0
	for i := range entries {
		if entries[i].openMS <= atMS {
			continue
		}
		if probed == resumeProbe {
			break
		}
		probed++
		if err := readManifest(ctx, store, &entries[i]); err != nil {
			return res, err
		}
		if entries[i].manifest == nil {
			continue
		}
		_, _, err := load(ctx, store, fs, *entries[i].manifest)
		if err == nil {
			res.ResumeAtMS = entries[i].openMS
			break
		}
		if _, ok := loadReason(err); !ok {
			return res, err
		}
	}
	return res, nil
}

// listEntries groups the market's keys by segment. A manifest whose
// segment object is gone still yields an entry, so the deletion surfaces
// as a missing segment rather than as silence.
func listEntries(ctx context.Context, store Store, m Market) ([]entry, error) {
	keys, err := store.List(ctx, m.Prefix())
	if err != nil {
		return nil, err
	}
	bySegment := map[string]*entry{}
	var out []*entry
	for _, k := range keys {
		var seg string
		switch {
		case strings.HasSuffix(k, segmentSuffix):
			seg = k
		case strings.HasSuffix(k, manifestSuffix):
			seg = strings.TrimSuffix(k, manifestSuffix) + segmentSuffix
		default:
			continue
		}
		openMS, ok := keyOpenMS(k)
		if !ok {
			continue
		}
		if _, seen := bySegment[seg]; !seen {
			e := &entry{segment: seg, openMS: openMS}
			bySegment[seg] = e
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].segment < out[j].segment })
	entries := make([]entry, len(out))
	for i, e := range out {
		entries[i] = *e
	}
	return entries, nil
}

func readManifest(ctx context.Context, store Store, e *entry) error {
	if e.manifest != nil || e.bad {
		return nil
	}
	raw, err := store.Get(ctx, ManifestKey(e.segment))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var mf Manifest
	if err := json.Unmarshal(raw, &mf); err != nil || mf.SegmentKey() != e.segment {
		e.bad = true
		return nil
	}
	e.manifest = &mf
	return nil
}
