package access

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/access/accessdb"
	"github.com/mioxin/arb-info/internal/metrics"
)

// Close codes sent to a stream whose access ended.
const (
	CloseRevoked      = 4401 // the credential, grant or account was revoked
	CloseUnverifiable = 1011 // access could not be re-checked in time
)

// Why Track refuses a stream.
var (
	ErrAccountStreams = errors.New("access: the account has too many open streams")
	ErrAllStreams     = errors.New("access: the replica has too many open streams")
)

// StreamClosed is the cancellation cause of a stream whose access ended. The
// stream handler turns it into a WebSocket close frame.
type StreamClosed struct {
	Code   int
	Reason string
}

func (e *StreamClosed) Error() string { return "access: stream closed: " + e.Reason }

// WebSocketClose reports the close frame to send.
func (e *StreamClosed) WebSocketClose() (int, string) { return e.Code, e.Reason }

// Streams tracks open streams per credential and re-validates them, so a
// revocation reaches streams on every replica within the bound.
type Streams struct {
	mu        sync.Mutex
	open      map[*stream]struct{}
	perUser   map[pgtype.UUID]int
	maxPer    int
	maxTotal  int
	check     func(ctx context.Context, sessions, keys []pgtype.UUID) (map[pgtype.UUID]bool, error)
	interval  time.Duration
	staleness time.Duration
	now       func() time.Time
	logger    *slog.Logger
}

type stream struct {
	kind      Kind
	user      pgtype.UUID
	cred      pgtype.UUID
	cancel    context.CancelCauseFunc
	validated time.Time
}

// StreamsConfig tunes the sweep: every Interval (default 1s) all open
// streams are re-checked in one query. A stream whose last successful check
// started more than Staleness (default 2.5s) ago is closed even when the
// check itself fails: one failed sweep is tolerated, the second closes the
// stream. With the 1s query timeout a revocation reaches open streams
// within about 2s and an unverifiable stream closes within about 3s, plus
// at most one in-flight frame write to a slow client (api writeTimeout).
type StreamsConfig struct {
	MaxPerUser   int           // open streams per account, default 5
	MaxTotal     int           // open streams of this replica, default 200 (docs/operations/capacity.md)
	QueryTimeout time.Duration // default 1s
	Interval     time.Duration
	Staleness    time.Duration
	Now          func() time.Time
	Logger       *slog.Logger
}

// NewStreams builds the registry over its own pool, so request load
// cannot starve the sweep and close healthy streams.
func NewStreams(pool *pgxpool.Pool, cfg StreamsConfig) *Streams {
	q := accessdb.New(pool)
	timeout := cfg.QueryTimeout
	if timeout <= 0 {
		timeout = time.Second
	}
	return newStreams(func(ctx context.Context, sessions, keys []pgtype.UUID) (map[pgtype.UUID]bool, error) {
		return stillValid(ctx, q, timeout, sessions, keys)
	}, cfg)
}

func newStreams(check func(context.Context, []pgtype.UUID, []pgtype.UUID) (map[pgtype.UUID]bool, error), cfg StreamsConfig) *Streams {
	if cfg.MaxPerUser <= 0 {
		cfg.MaxPerUser = 5
	}
	if cfg.MaxTotal <= 0 {
		cfg.MaxTotal = 200
	}
	if cfg.Interval <= 0 {
		cfg.Interval = time.Second
	}
	if cfg.Staleness <= 0 {
		cfg.Staleness = 2500 * time.Millisecond
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Streams{
		open: make(map[*stream]struct{}), perUser: make(map[pgtype.UUID]int),
		maxPer: cfg.MaxPerUser, maxTotal: cfg.MaxTotal, check: check, interval: cfg.Interval,
		staleness: cfg.Staleness, now: cfg.Now, logger: cfg.Logger,
	}
}

// Track registers a stream opened by p, whose context is cancelled with a
// *StreamClosed cause when its access ends. It fails with ErrAccountStreams
// when p's account already has the maximum number of open streams, and with
// ErrAllStreams when the replica has.
func (s *Streams) Track(p Principal, cancel context.CancelCauseFunc) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.perUser[p.UserID] >= s.maxPer {
		return nil, ErrAccountStreams
	}
	if len(s.open) >= s.maxTotal {
		return nil, ErrAllStreams
	}
	st := &stream{kind: p.Kind, user: p.UserID, cred: p.Credential, cancel: cancel, validated: s.now()}
	s.open[st] = struct{}{}
	s.perUser[p.UserID]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.open[st]; !ok {
			return
		}
		delete(s.open, st)
		if s.perUser[st.user]--; s.perUser[st.user] == 0 {
			delete(s.perUser, st.user)
		}
	}, nil
}

// Metrics are the registry's collectors.
func (s *Streams) Metrics() []prometheus.Collector {
	return []prometheus.Collector{
		metrics.Gauge("arb_api_streams_open", "Open WebSocket streams.", nil, func() float64 {
			s.mu.Lock()
			defer s.mu.Unlock()
			return float64(len(s.open))
		}),
	}
}

// Run sweeps until ctx ends.
func (s *Streams) Run(ctx context.Context) error {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			s.Sweep(ctx)
		}
	}
}

// Sweep re-validates every open stream once.
func (s *Streams) Sweep(ctx context.Context) {
	s.mu.Lock()
	var sessions, keys []pgtype.UUID
	seen := make(map[pgtype.UUID]bool)
	for st := range s.open {
		if seen[st.cred] {
			continue
		}
		seen[st.cred] = true
		if st.kind == KindSession {
			sessions = append(sessions, st.cred)
		} else {
			keys = append(keys, st.cred)
		}
	}
	s.mu.Unlock()
	if len(seen) == 0 {
		return
	}

	started := s.now()
	valid, err := s.check(ctx, sessions, keys)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.logger.Warn("stream access check failed", "error", err)
	}
	for st := range s.open {
		switch {
		case err == nil && valid[st.cred]:
			st.validated = started
		case err == nil && seen[st.cred]:
			st.cancel(&StreamClosed{Code: CloseRevoked, Reason: "access revoked"})
		case now.Sub(st.validated) > s.staleness:
			// Fail closed: access that cannot be re-checked ends.
			st.cancel(&StreamClosed{Code: CloseUnverifiable, Reason: "access unverifiable"})
		}
	}
}
