// Package api serves the current signal projection: a REST snapshot at
// GET /v1/signals and the ordered change stream at GET /v1/stream, both in
// the v1 event vocabulary and for one view (preset and budget size) at a
// time. The frames come from a projection mirror, so every API replica
// serves the same committed state. It also serves the topology's presets
// and markets, the retained history and the server clock.
package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/projection"
)

// writeTimeout bounds one frame write to a stream client. A revoked
// stream finishes at most one in-flight write before its close frame.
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
	closed  *prometheus.CounterVec
}

// Why the server ended a stream; other ends are the client's or a shutdown.
const (
	closedSlow         = "slow"
	closedRevoked      = "revoked"
	closedUnverifiable = "unverifiable"
)

// NewServer binds the feed, the view resolver and the clock that decides
// signal expiry.
func NewServer(feed Feed, resolve Resolver, now func() int64) *Server {
	s := &Server{feed: feed, resolve: resolve, now: now, closed: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "arb_api_streams_closed_total",
		Help: "Streams that the server ended: the client was too slow, its access was revoked, or its access could not be checked.",
	}, []string{"reason"})}
	for _, reason := range []string{closedSlow, closedRevoked, closedUnverifiable} {
		s.closed.WithLabelValues(reason)
	}
	return s
}

// Metrics are the server's collectors.
func (s *Server) Metrics() []prometheus.Collector { return []prometheus.Collector{s.closed} }

// Routes are the snapshot and stream endpoints behind the access checks.
func (s *Server) Routes() []access.Route {
	return []access.Route{
		{Pattern: "GET /v1/signals", Auth: access.AuthData, Handler: http.HandlerFunc(s.serveSignals)},
		{Pattern: "GET /v1/stream", Auth: access.AuthStream, Handler: http.HandlerFunc(s.serveStream)},
	}
}

// ReadRoutes are the catalog, history and clock endpoints behind the
// access checks. History and the catalog need the read scope but no saved
// view: their filters are optional.
func ReadRoutes(catalog *Catalog, history *History, now func() int64) []access.Route {
	return []access.Route{
		{Pattern: "GET /v1/presets", Auth: access.AuthAny(access.ScopeRead), Handler: catalog.Presets()},
		{Pattern: "GET /v1/markets", Auth: access.AuthAny(access.ScopeRead), Handler: catalog.Markets()},
		{Pattern: "GET /v1/history", Auth: access.AuthAny(access.ScopeRead), Handler: history},
		{Pattern: "GET /v1/clock", Auth: access.AuthPublic, Handler: Clock(now)},
	}
}

// Handler wires the snapshot and stream endpoints without access checks
// (the slice stand).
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
	// Nothing on the connection may share it: the library closes the
	// connection on a cancelled read or write, before the close frame
	// could be written. The loop observes it instead.
	ctx := r.Context()
	peer := conn.CloseRead(context.WithoutCancel(ctx))
	for {
		select {
		case <-peer.Done():
			return
		case <-ctx.Done():
			s.closeWithCause(ctx, conn)
			return
		case frame, ok := <-sub.Frames():
			if !ok {
				s.closed.WithLabelValues(closedSlow).Inc()
				conn.Close(websocket.StatusPolicyViolation, "subscriber too slow")
				return
			}
			// select picks at random among ready cases: a revoked stream
			// gets no further frame.
			if ctx.Err() != nil {
				s.closeWithCause(ctx, conn)
				return
			}
			// A client that stops reading must not pin the handler.
			wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
			err := conn.Write(wctx, websocket.MessageText, frame)
			timedOut := wctx.Err() != nil
			cancel()
			if err != nil {
				if timedOut {
					s.closed.WithLabelValues(closedSlow).Inc()
				}
				conn.Close(websocket.StatusInternalError, "write failed")
				return
			}
		}
	}
}

// closeWithCause ends a stream whose request context is done with the
// close frame its cause carries (access revoked); other causes just drop
// the connection.
func (s *Server) closeWithCause(ctx context.Context, conn *websocket.Conn) {
	var closing interface{ WebSocketClose() (int, string) }
	if errors.As(context.Cause(ctx), &closing) {
		code, reason := closing.WebSocketClose()
		if code == access.CloseRevoked {
			s.closed.WithLabelValues(closedRevoked).Inc()
		} else {
			s.closed.WithLabelValues(closedUnverifiable).Inc()
		}
		conn.Close(websocket.StatusCode(code), reason)
	}
}
