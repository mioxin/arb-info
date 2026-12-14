// Package api serves the current signal projection: a REST snapshot at
// GET /v1/signals and the ordered change stream at GET /v1/stream, both in
// the v1 event vocabulary. The projection is an in-memory store owned by
// the stand; the durable NATS/Redis lifecycle of stage 6 will replace the
// transport behind the same contract.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/engine"
)

// subscriberBuffer bounds the change queue per WebSocket client. A client
// that falls further behind is disconnected rather than delayed.
const subscriberBuffer = 1024

// Snapshot is the stream.snapshot.v1 payload served by REST and sent as a
// WebSocket's first frame.
type Snapshot struct {
	Type    string          `json:"type"`
	Epoch   string          `json:"epoch"`
	Cursor  int64           `json:"cursor"`
	Signals []engine.Signal `json:"signals"`
}

// Change is one stream.change.v1 frame.
type Change struct {
	Type   string          `json:"type"`
	Epoch  string          `json:"epoch"`
	Cursor int64           `json:"cursor"`
	Change json.RawMessage `json:"change"`
}

// Store is the current projection: the active signals keyed by episode,
// the change cursor, and the live subscribers.
type Store struct {
	epoch       string
	mu          sync.Mutex
	cursor      int64
	active      map[string]engine.Signal
	subscribers map[int64]chan Change
	nextSub     int64
}

// NewStore returns an empty projection for the given view epoch.
func NewStore(epoch string) *Store {
	return &Store{
		epoch:       epoch,
		active:      map[string]engine.Signal{},
		subscribers: map[int64]chan Change{},
	}
}

// Apply advances the projection with one engine mutation and returns the
// cursor of the recorded change.
func (s *Store) Apply(mut engine.Mutation) (int64, error) {
	raw, err := json.Marshal(mut)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.cursor++
	cursor := s.cursor
	switch m := mut.(type) {
	case engine.Upsert:
		s.active[m.Signal.EpisodeID] = m.Signal
	case engine.Withdrawal:
		delete(s.active, m.EpisodeID)
	}
	change := Change{Type: "stream.change.v1", Epoch: s.epoch, Cursor: cursor, Change: raw}
	for id, ch := range s.subscribers {
		select {
		case ch <- change:
		default:
			close(ch)
			delete(s.subscribers, id)
		}
	}
	s.mu.Unlock()
	return cursor, nil
}

// snapshotLocked renders the current view; signals are sorted by episode
// id so the payload is byte-stable.
func (s *Store) snapshotLocked() Snapshot {
	ids := make([]string, 0, len(s.active))
	for id := range s.active {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	signals := make([]engine.Signal, 0, len(ids))
	for _, id := range ids {
		signals = append(signals, s.active[id])
	}
	return Snapshot{
		Type:    "stream.snapshot.v1",
		Epoch:   s.epoch,
		Cursor:  s.cursor,
		Signals: signals,
	}
}

// Handler wires the projection's HTTP surface.
func (s *Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/signals", s.serveSignals)
	mux.HandleFunc("GET /v1/stream", s.serveStream)
	return mux
}

func (s *Store) serveSignals(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	snap := s.snapshotLocked()
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if err := enc.Encode(snap); err != nil {
		http.Error(w, "encode snapshot: "+err.Error(), http.StatusInternalServerError)
	}
}

// serveStream upgrades one client, sends the snapshot under the lock and
// then streams every applied change in cursor order.
func (s *Store) serveStream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx := r.Context()
	ch := make(chan Change, subscriberBuffer)
	s.mu.Lock()
	s.nextSub++
	id := s.nextSub
	s.subscribers[id] = ch
	snap := s.snapshotLocked()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subscribers, id)
		s.mu.Unlock()
	}()

	if err := writeJSON(ctx, conn, snap); err != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case change, ok := <-ch:
			if !ok {
				conn.Close(websocket.StatusPolicyViolation, "subscriber too slow")
				return
			}
			if err := writeJSON(ctx, conn, change); err != nil {
				return
			}
		}
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, raw)
}
