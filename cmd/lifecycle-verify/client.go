package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

// frame is a stream.snapshot.v1 or stream.change.v1 frame, or the REST
// snapshot (same shape as the stream snapshot).
type frame struct {
	Type    string            `json:"type"`
	Epoch   string            `json:"epoch"`
	Cursor  int64             `json:"cursor"`
	Signals []json.RawMessage `json:"signals"`
	Change  json.RawMessage   `json:"change"`
}

type mutation struct {
	Type      string `json:"type"`
	EpisodeID string `json:"episode_id"`
	Revision  int64  `json:"revision"`
	Signal    *struct {
		EpisodeID string `json:"episode_id"`
		Revision  int64  `json:"revision"`
		ExpiresAt int64  `json:"expires_at_ms"`
	} `json:"signal"`
}

func (f frame) mutation() (mutation, error) {
	var m mutation
	err := json.Unmarshal(f.Change, &m)
	if m.Signal != nil {
		m.EpisodeID, m.Revision = m.Signal.EpisodeID, m.Signal.Revision
	}
	return m, err
}

// episodes lists the signal episode IDs of a snapshot, sorted.
func (f frame) episodes() []string {
	out := make([]string, 0, len(f.Signals))
	for _, raw := range f.Signals {
		var s struct {
			EpisodeID string `json:"episode_id"`
		}
		_ = json.Unmarshal(raw, &s)
		out = append(out, s.EpisodeID)
	}
	sort.Strings(out)
	return out
}

func (h *harness) rest(ctx context.Context, query string) (frame, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.api.Base+"/v1/signals"+query, nil)
	if err != nil {
		return frame{}, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return frame{}, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return frame{}, resp.StatusCode, err
	}
	var f frame
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &f); err != nil {
			return frame{}, resp.StatusCode, fmt.Errorf("decode %s: %w", body, err)
		}
	}
	return f, resp.StatusCode, nil
}

// wsClient keeps reading one view's stream and maintains the client-side
// state a browser would: replace on snapshot, apply each change in order.
type wsClient struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	frames []frame
	err    error
	epoch  string
	cursor int64
	active map[string]bool
	// violations records cursor discontinuities within one snapshot epoch.
	violations []string
	done       chan struct{}
}

func (h *harness) dial(ctx context.Context, query string) (*wsClient, error) {
	url := "ws" + strings.TrimPrefix(h.api.Base, "http") + "/v1/stream" + query
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + h.key}},
	})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(1 << 22)
	c := &wsClient{conn: conn, active: map[string]bool{}, done: make(chan struct{})}
	go c.read(ctx)
	return c, nil
}

func (c *wsClient) read(ctx context.Context) {
	defer close(c.done)
	for {
		_, raw, err := c.conn.Read(ctx)
		if err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			return
		}
		var f frame
		if err := json.Unmarshal(raw, &f); err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			return
		}
		c.apply(f)
	}
}

func (c *wsClient) apply(f frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames = append(c.frames, f)
	switch f.Type {
	case "stream.snapshot.v1":
		c.epoch, c.cursor = f.Epoch, f.Cursor
		c.active = map[string]bool{}
		for _, id := range f.episodes() {
			c.active[id] = true
		}
	case "stream.change.v1":
		if f.Epoch != c.epoch || f.Cursor != c.cursor+1 {
			c.violations = append(c.violations, fmt.Sprintf("change %s/%d after %s/%d", f.Epoch, f.Cursor, c.epoch, c.cursor))
		}
		c.cursor = f.Cursor
		m, err := f.mutation()
		if err != nil {
			c.violations = append(c.violations, "undecodable change: "+err.Error())
			return
		}
		if m.Type == "signal.withdraw.v1" {
			delete(c.active, m.EpisodeID)
		} else {
			c.active[m.EpisodeID] = true
		}
	}
}

// view returns a copy of the client state.
func (c *wsClient) view() (epoch string, cursor int64, active []string, frames int, violations []string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.active {
		active = append(active, id)
	}
	sort.Strings(active)
	return c.epoch, c.cursor, active, len(c.frames), append([]string(nil), c.violations...), c.err
}

func (c *wsClient) snapshots() []frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []frame
	for _, f := range c.frames {
		if f.Type == "stream.snapshot.v1" {
			out = append(out, f)
		}
	}
	return out
}

func (c *wsClient) close() {
	c.conn.Close(websocket.StatusNormalClosure, "")
	<-c.done
}

func (h *harness) wsStatus(ctx context.Context, query string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.api.Base+"/v1/stream"+query, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
