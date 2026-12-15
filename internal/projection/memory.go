package projection

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mioxin/arb-info/internal/signals"
)

// Memory is an in-process Store with the same fence, view and log rules as
// the Redis store. The slice stand serves from it; the shared behaviour
// test runs against both. Its log keeps at most logLimit entries.
type Memory struct {
	mu       sync.Mutex
	epoch    string
	gseq     int64
	lastSeq  uint64
	cursors  map[string]int64
	active   map[string]Item
	fences   map[string]int64
	pepochs  map[string]int64 // partition -> stored ownership epoch
	log      []Entry
	logLimit int
	notify   chan struct{}
}

// NewMemory returns an empty store with a fixed epoch.
func NewMemory(epoch string, logLimit int) *Memory {
	return &Memory{
		epoch:    epoch,
		cursors:  map[string]int64{},
		active:   map[string]Item{},
		fences:   map[string]int64{},
		pepochs:  map[string]int64{},
		logLimit: logLimit,
		notify:   make(chan struct{}),
	}
}

// Apply commits one mutation.
func (s *Memory) Apply(_ context.Context, m Mutation) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, dup := s.advanceSeq(m.StreamSeq)
	if dup {
		return res, nil
	}
	if m.Partition != "" {
		stored, ok := s.pepochs[m.Partition]
		if signals.FenceEpoch(stored, ok, m.Epoch, false) != signals.FenceApply {
			res.Outcome = EpochFenced
			return res, nil
		}
	}
	if rev, ok := s.fences[m.EpisodeID]; ok && rev >= m.Revision {
		res.Outcome = Fenced
		return res, nil
	}
	s.fences[m.EpisodeID] = m.Revision
	view := m.View
	var item *Item
	if m.Withdraw {
		cur, ok := s.active[m.EpisodeID]
		if !ok {
			res.Outcome = Inactive
			return res, nil
		}
		view = cur.View
		delete(s.active, m.EpisodeID)
	} else {
		it := Item{View: m.View, ExpiresAtMS: m.ExpiresAtMS, Signal: append(json.RawMessage(nil), m.Signal...)}
		s.active[m.EpisodeID] = it
		item = &it
	}
	s.append(view, m.EpisodeID, item, append(json.RawMessage(nil), m.Change...))
	s.wake()
	res.Outcome = Applied
	return res, nil
}

// Raise applies an epoch marker: at or above the partition's stored epoch
// it stores the epoch and withdraws every active episode of the partition
// opened under an older epoch that had not expired at the marker's time,
// in episode order; below it the marker is dropped.
func (s *Memory) Raise(_ context.Context, mk EpochMarker) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, dup := s.advanceSeq(mk.StreamSeq)
	if dup {
		return res, nil
	}
	stored, ok := s.pepochs[mk.Partition]
	if signals.FenceEpoch(stored, ok, mk.Epoch, true) != signals.FenceRaise {
		res.Outcome = EpochFenced
		return res, nil
	}
	s.pepochs[mk.Partition] = mk.Epoch
	var closing []string
	for id, it := range s.active {
		if mk.closes(id) && it.ExpiresAtMS >= mk.AtMS {
			closing = append(closing, id)
		}
	}
	slices.Sort(closing)
	for _, id := range closing {
		it := s.active[id]
		rev := s.fences[id] + 1
		s.fences[id] = rev
		delete(s.active, id)
		s.append(it.View, id, nil, mk.closeChange(id, rev, it.ExpiresAtMS))
	}
	if len(closing) > 0 {
		s.wake()
	}
	res.Outcome, res.Closed = Raised, len(closing)
	return res, nil
}

// advanceSeq applies the redelivery and continuity check of a stream
// sequence; zero disables it.
func (s *Memory) advanceSeq(seq uint64) (res Result, duplicate bool) {
	if seq == 0 {
		return res, false
	}
	if seq == s.lastSeq {
		return Result{Outcome: Duplicate}, true
	}
	// A jump lost messages; a lower sequence means a recreated stream.
	res.StreamGap = s.lastSeq != 0 && (seq > s.lastSeq+1 || seq < s.lastSeq)
	s.lastSeq = seq
	return res, false
}

// append logs one committed change of a view.
func (s *Memory) append(view, episode string, item *Item, change json.RawMessage) {
	s.cursors[view]++
	s.gseq++
	s.log = append(s.log, Entry{
		Gseq: s.gseq, Epoch: s.epoch, View: view, Cursor: s.cursors[view],
		Episode: episode, Item: item, Change: change,
	})
	if len(s.log) > s.logLimit {
		s.log = s.log[len(s.log)-s.logLimit:]
	}
}

// wake releases every Tail waiting for new entries.
func (s *Memory) wake() {
	close(s.notify)
	s.notify = make(chan struct{})
}

// Prune drops active signals that expired before nowMS without a log
// entry: clients already hide a signal past its inclusive expiry.
func (s *Memory) Prune(_ context.Context, nowMS int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, it := range s.active {
		if it.ExpiresAtMS < nowMS {
			delete(s.active, id)
			n++
		}
	}
	return n, nil
}

// Snapshot returns a consistent copy of the state.
func (s *Memory) Snapshot(context.Context) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return State{Epoch: s.epoch, Gseq: s.gseq, Cursors: maps.Clone(s.cursors), Active: maps.Clone(s.active)}, nil
}

// Head returns the epoch and global sequence.
func (s *Memory) Head(context.Context) (string, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch, s.gseq, nil
}

// Tail returns the retained entries after gseq, waiting up to block.
func (s *Memory) Tail(ctx context.Context, afterGseq int64, block time.Duration) ([]Entry, error) {
	timer := time.NewTimer(block)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if afterGseq < s.gseq {
			var out []Entry
			for _, e := range s.log {
				if e.Gseq > afterGseq {
					out = append(out, e)
				}
			}
			s.mu.Unlock()
			if len(out) == 0 {
				return nil, fmt.Errorf("projection: entries after %d were trimmed", afterGseq)
			}
			return out, nil
		}
		wait := s.notify
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, nil
		case <-wait:
		}
	}
}
