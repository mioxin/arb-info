// Package api serves the current signal projection: a REST snapshot at
// GET /v1/signals and the ordered change stream at GET /v1/stream, both in
// the v1 event vocabulary and for one view (preset and budget size) at a
// time. The frames come from a projection mirror, so every API replica
// serves the same committed state.
package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/projection"
)

// writeTimeout bounds one frame write to a stream client.
const writeTimeout = 5 * time.Second

// Feed is the projection the server reads.
type Feed interface {
	View(view string, nowMS int64) (frame []byte, ok bool)
	Subscribe(view string, now func() int64) (*projection.Subscription, bool)
}

// Resolver maps the preset_version and requested_quote query parameters to
// a view key. It returns an error for an unknown preset or size; empty
// parameters select the default view.
type Resolver func(preset, size string) (string, error)

// Server serves one feed.
type Server struct {
	feed    Feed
	resolve Resolver
	now     func() int64
}

// NewServer binds the feed, the view resolver and the clock that decides
// signal expiry.
func NewServer(feed Feed, resolve Resolver, now func() int64) *Server {
	return &Server{feed: feed, resolve: resolve, now: now}
}

// Handler wires the HTTP surface.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/signals", s.serveSignals)
	mux.HandleFunc("GET /v1/stream", s.serveStream)
	return mux
}

func (s *Server) view(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := r.URL.Query()
	view, err := s.resolve(q.Get("preset_version"), q.Get("requested_quote"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return "", false
	}
	return view, true
}

func (s *Server) serveSignals(w http.ResponseWriter, r *http.Request) {
	view, ok := s.view(w, r)
	if !ok {
		return
	}
	frame, ok := s.feed.View(view, s.now())
	if !ok {
		http.Error(w, "projection is not ready", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(frame, '\n'))
}

// serveStream upgrades one client and relays its view's frames. A client
// that falls behind its bounded buffer is disconnected; it reconnects and
// starts again from a snapshot.
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request) {
	view, ok := s.view(w, r)
	if !ok {
		return
	}
	sub, ok := s.feed.Subscribe(view, s.now)
	if !ok {
		http.Error(w, "projection is not ready", http.StatusServiceUnavailable)
		return
	}
	defer sub.Close()
	// A stream outlives the server's per-request write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()

	// The request context may end with a closing cause (access revoked).
	// The peer reader must not share it: a cancelled read tears the
	// connection down before the close frame could be written.
	ctx := r.Context()
	peer := conn.CloseRead(context.WithoutCancel(ctx))
	for {
		select {
		case <-peer.Done():
			return
		case <-ctx.Done():
			var closing interface{ WebSocketClose() (int, string) }
			if errors.As(context.Cause(ctx), &closing) {
				code, reason := closing.WebSocketClose()
				conn.Close(websocket.StatusCode(code), reason)
			}
			return
		case frame, ok := <-sub.Frames():
			if !ok {
				conn.Close(websocket.StatusPolicyViolation, "subscriber too slow")
				return
			}
			// A client that stops reading must not pin the handler.
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.Write(wctx, websocket.MessageText, frame)
			cancel()
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					conn.Close(websocket.StatusInternalError, "write failed")
				}
				return
			}
		}
	}
}
