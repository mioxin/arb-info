package signals

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

// RefreshSubject is the NATS Core broadcast that asks every engine to
// re-assert its markers and republish its active signals. Consumers send
// it after a stream gap or a dropped mutation of a higher epoch than the
// stored one (docs/contracts/v1/README.md).
const RefreshSubject = "engine.refresh.v1"

// refreshEvery bounds the refresh broadcasts of one process.
const refreshEvery = 2 * time.Second

// CorePublisher sends a NATS Core message; *nats.Conn is one.
type CorePublisher interface {
	Publish(subject string, data []byte) error
}

// Refresher broadcasts coalesced refresh requests. A refresh republishes
// every active signal of every partition, so requests are throttled to
// one per refreshEvery; a request inside the window is sent once at its
// end, never dropped.
type Refresher struct {
	conn   CorePublisher
	active func() bool
	logger *slog.Logger

	mu      sync.Mutex
	last    time.Time
	pending bool
}

// NewRefresher builds a refresher that publishes on conn while active
// reports true; a request while inactive, such as a trailing send after
// shutdown, is skipped.
func NewRefresher(conn CorePublisher, active func() bool, logger *slog.Logger) (*Refresher, error) {
	if conn == nil || active == nil {
		return nil, errors.New("signals: refresher needs a connection and an activity check")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Refresher{conn: conn, active: active, logger: logger}, nil
}

// Request asks every engine, this one included, to re-assert its markers
// and republish its signals.
func (r *Refresher) Request() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending {
		return
	}
	if wait := refreshEvery - time.Since(r.last); wait > 0 {
		r.pending = true
		time.AfterFunc(wait, func() {
			r.mu.Lock()
			r.pending = false
			r.mu.Unlock()
			r.Request()
		})
		return
	}
	if !r.active() {
		return
	}
	r.last = time.Now()
	if err := r.conn.Publish(RefreshSubject, []byte("{}")); err != nil {
		r.logger.Warn("refresh broadcast failed", "error", err)
	}
}
