package projection

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sync"
	"time"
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
		logLimit: logLimit,
		notify:   make(chan struct{}),
	}
}

// Apply commits one mutation.
func (s *Memory) Apply(_ context.Context, m Mutation) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var res Result
	if m.StreamSeq != 0 {
		if m.StreamSeq == s.lastSeq {
			return Result{Outcome: Duplicate}, nil
		}
		// A jump lost messages; a lower sequence means a recreated stream.
		res.StreamGap = s.lastSeq != 0 && (m.StreamSeq > s.lastSeq+1 || m.StreamSeq < s.lastSeq)
		s.lastSeq = m.StreamSeq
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
	s.cursors[view]++
	s.gseq++
	s.log = append(s.log, Entry{
		Gseq: s.gseq, Epoch: s.epoch, View: view, Cursor: s.cursors[view],
		Episode: m.EpisodeID, Item: item, Change: append(json.RawMessage(nil), m.Change...),
	})
	if len(s.log) > s.logLimit {
		s.log = s.log[len(s.log)-s.logLimit:]
	}
	close(s.notify)
	s.notify = make(chan struct{})
	res.Outcome = Applied
	return res, nil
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
