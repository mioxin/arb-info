package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/qaproc"
)

// snapshot is the REST snapshot of the default view, or a stream frame.
type snapshot struct {
	Type    string            `json:"type"`
	Epoch   string            `json:"epoch"`
	Cursor  int64             `json:"cursor"`
	Signals []json.RawMessage `json:"signals"`
	Change  json.RawMessage   `json:"change"`
}

// episodes lists the snapshot's episode IDs, sorted.
func (s snapshot) episodes() []string {
	out := make([]string, 0, len(s.Signals))
	for _, raw := range s.Signals {
		var sig struct {
			EpisodeID string `json:"episode_id"`
		}
		_ = json.Unmarshal(raw, &sig)
		out = append(out, sig.EpisodeID)
	}
	slices.Sort(out)
	return out
}

// rest reads one replica's REST snapshot of the default view.
func (h *harness) rest(ctx context.Context, api *qaproc.Process) (snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.Base+"/v1/signals", nil)
	if err != nil {
		return snapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return snapshot{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return snapshot{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return snapshot{}, fmt.Errorf("%s /v1/signals %d", api.Name, resp.StatusCode)
	}
	var s snapshot
	if err := json.Unmarshal(body, &s); err != nil {
		return snapshot{}, fmt.Errorf("decode %s snapshot: %w", api.Name, err)
	}
	return s, nil
}

// frame is one stream frame reduced to what the state needs.
type frame struct {
	snapshot bool
	epoch    string
	cursor   int64
	episodes []string // snapshot
	episode  string   // change
	withdraw bool     // change
}

// stream follows one replica's WebSocket stream of the default view.
type stream struct {
	conn *websocket.Conn
	done chan struct{}

	mu     sync.Mutex
	frames []frame
	err    error
}

func (h *harness) dial(ctx context.Context, api *qaproc.Process) (*stream, error) {
	url := "ws" + strings.TrimPrefix(api.Base, "http") + "/v1/stream"
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + h.key}},
	})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(1 << 22)
	s := &stream{conn: conn, done: make(chan struct{})}
	go s.read(ctx)
	return s, nil
}

func (s *stream) read(ctx context.Context) {
	defer close(s.done)
	for {
		_, raw, err := s.conn.Read(ctx)
		var f frame
		if err == nil {
			f, err = decodeFrame(raw)
		}
		s.mu.Lock()
		if err != nil {
			s.err = err
			s.mu.Unlock()
			return
		}
		s.frames = append(s.frames, f)
		s.mu.Unlock()
	}
}

func decodeFrame(raw []byte) (frame, error) {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return frame{}, err
	}
	f := frame{snapshot: s.Type == "stream.snapshot.v1", epoch: s.Epoch, cursor: s.Cursor}
	if f.snapshot {
		f.episodes = s.episodes()
		return f, nil
	}
	var m struct {
		Type      string `json:"type"`
		EpisodeID string `json:"episode_id"`
		Signal    *struct {
			EpisodeID string `json:"episode_id"`
		} `json:"signal"`
	}
	if err := json.Unmarshal(s.Change, &m); err != nil {
		return frame{}, err
	}
	f.episode, f.withdraw = m.EpisodeID, m.Type == "signal.withdraw.v1"
	if m.Signal != nil {
		f.episode = m.Signal.EpisodeID
	}
	return f, nil
}

// stateAt rebuilds the client state at (epoch, cursor): the newest
// snapshot of the epoch at or before the cursor, then every change after
// it. ok is false when the stream did not cover that point contiguously.
func (s *stream) stateAt(epoch string, cursor int64) (active []string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := -1
	for i, f := range s.frames {
		if f.snapshot && f.epoch == epoch && f.cursor <= cursor {
			start = i
		}
	}
	if start < 0 {
		return nil, false
	}
	state := map[string]bool{}
	for _, id := range s.frames[start].episodes {
		state[id] = true
	}
	at := s.frames[start].cursor
	for _, f := range s.frames[start+1:] {
		if at == cursor {
			break
		}
		if f.snapshot || f.epoch != epoch || f.cursor != at+1 {
			return nil, false
		}
		at = f.cursor
		if f.withdraw {
			delete(state, f.episode)
		} else {
			state[f.episode] = true
		}
	}
	if at != cursor {
		return nil, false
	}
	for id := range state {
		active = append(active, id)
	}
	slices.Sort(active)
	return active, true
}

func (s *stream) close() {
	s.conn.Close(websocket.StatusNormalClosure, "")
	<-s.done
}
