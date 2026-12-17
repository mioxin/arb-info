package notify

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// leaderLockKey is the PostgreSQL session advisory lock that elects the one
// active notifier ("arb.noti" in ASCII).
const leaderLockKey int64 = 0x6172622e6e6f7469

// Election timings (docs/contracts/v1/README.md, "Notifier"). The lock
// session ends at most lockIdleTimeout after its holder froze or vanished;
// a live holder checks it every checkEvery, so its idle gaps stay far
// below that. A term is valid only while its last successful check
// started less than staleAfter ago, well inside lockIdleTimeout.
const (
	lockIdleTimeout = "5s"
	checkEvery      = time.Second
	checkTimeout    = time.Second
	staleAfter      = 2500 * time.Millisecond
	standbyRetry    = 2 * time.Second
)

// keepAliveDial dials PostgreSQL with short TCP keepalives, so a vanished
// server is noticed within seconds. pgx has no libpq keepalives_*
// settings: they would be sent to the server as unknown parameters.
func keepAliveDial() pgconn.DialFunc {
	d := &net.Dialer{
		Timeout:         5 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 2},
	}
	return d.DialContext
}

// Lease is one leadership term. Valid is false while the term's liveness
// is unproven: work waits (Wait) instead of stepping down, and only a
// failed check ends the term. A frozen and resumed process therefore does
// nothing before it notices that it lost the lock.
type Lease struct {
	staleAfter time.Duration
	stale      *atomic.Int64
	logger     *slog.Logger

	mu     sync.Mutex
	lastOK time.Time     // start of the last successful check
	ok     chan struct{} // closed by the next successful check
}

func newLease(start time.Time, staleAfter time.Duration, stale *atomic.Int64, logger *slog.Logger) *Lease {
	return &Lease{staleAfter: staleAfter, stale: stale, logger: logger, lastOK: start, ok: make(chan struct{})}
}

// Valid reports whether the last successful liveness check started less
// than the staleness bound ago.
func (l *Lease) Valid() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Since(l.lastOK) < l.staleAfter
}

// Wait blocks until the lease is valid or ctx ends.
func (l *Lease) Wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		valid, next := time.Since(l.lastOK) < l.staleAfter, l.ok
		l.mu.Unlock()
		if valid {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-next:
		}
	}
}

// succeeded records a successful check that started at start, and logs the
// stale period it ends, if any.
func (l *Lease) succeeded(start time.Time) {
	l.mu.Lock()
	gap := start.Sub(l.lastOK)
	l.lastOK = start
	close(l.ok)
	l.ok = make(chan struct{})
	l.mu.Unlock()
	if gap > l.staleAfter {
		l.stale.Add(1)
		l.logger.Warn("leader.stale", "stale_for", gap-l.staleAfter)
	}
}

// keepAlive checks liveness every interval until ctx ends; the first
// failed check ends the term through cancel.
func (l *Lease) keepAlive(ctx context.Context, cancel context.CancelFunc, check func(context.Context) error, every, timeout time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		start := time.Now()
		cctx, done := context.WithTimeout(ctx, timeout)
		err := check(cctx)
		done()
		if err != nil {
			if ctx.Err() == nil {
				l.logger.Warn("leader.lost", "reason", "liveness check failed", "error", err)
			}
			cancel()
			return
		}
		l.succeeded(start)
	}
}

// Elector keeps at most one notifier leading through a session advisory
// lock held on a dedicated connection.
type Elector struct {
	conn    *pgx.ConnConfig
	stats   *Stats
	logger  *slog.Logger
	leading atomic.Bool

	// Timings; tests shorten them.
	retry, every, timeout, staleAfter time.Duration
}

// NewElector builds an elector over a connection configuration of the
// notifier role.
func NewElector(conn *pgx.ConnConfig, stats *Stats, logger *slog.Logger) *Elector {
	c := conn.Copy()
	c.DialFunc = keepAliveDial()
	if c.RuntimeParams == nil {
		c.RuntimeParams = map[string]string{}
	}
	c.RuntimeParams["idle_session_timeout"] = lockIdleTimeout
	c.RuntimeParams["application_name"] = "arb-notifier-leader"
	return &Elector{
		conn: c, stats: stats, logger: logger,
		retry: standbyRetry, every: checkEvery, timeout: checkTimeout, staleAfter: staleAfter,
	}
}

// Leading reports whether this process holds a term.
func (e *Elector) Leading() bool { return e.leading.Load() }

// Run campaigns until ctx ends. Each term runs lead with the term's
// context; lead must return only after all of the term's work stopped,
// so a re-elected process never has orphan workers. A process that lost
// a term waits twice the standby retry before it campaigns again, so a
// standby takes over first.
func (e *Elector) Run(ctx context.Context, lead func(context.Context, *Lease) error) error {
	wait := time.Duration(0)
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		wait = e.retry
		conn, err := e.acquire(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			e.logger.Warn("leader election failed; retrying", "error", err)
		case conn != nil:
			e.serve(ctx, conn, lead)
			wait = 2 * e.retry
		}
		t.Reset(wait)
	}
}

// acquire connects and tries the lock; a nil connection without an error
// means another process leads.
func (e *Elector) acquire(ctx context.Context) (*pgx.Conn, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(cctx, e.conn)
	if err != nil {
		return nil, err
	}
	var ok bool
	if err := conn.QueryRow(cctx, `SELECT pg_try_advisory_lock($1)`, leaderLockKey).Scan(&ok); err != nil || !ok {
		closeConn(conn)
		return nil, err
	}
	return conn, nil
}

// serve runs one term on the lock connection.
func (e *Elector) serve(ctx context.Context, conn *pgx.Conn, lead func(context.Context, *Lease) error) {
	defer closeConn(conn)
	term, cancel := context.WithCancel(ctx)
	defer cancel()
	lease := newLease(time.Now(), e.staleAfter, &e.stats.StalePeriods, e.logger)
	var wg sync.WaitGroup
	wg.Go(func() {
		lease.keepAlive(term, cancel, func(c context.Context) error {
			_, err := conn.Exec(c, "SELECT 1")
			return err
		}, e.every, e.timeout)
	})
	e.stats.Terms.Add(1)
	e.leading.Store(true)
	e.logger.Info("leader.acquired")
	err := lead(term, lease)
	e.leading.Store(false)
	cancel()
	wg.Wait()
	switch {
	case ctx.Err() != nil:
		e.logger.Info("leader.released", "reason", "shutdown")
	case err != nil:
		e.logger.Error("leader.lost", "reason", "term failed", "error", err)
	default:
		e.logger.Warn("leader.lost", "reason", "term ended")
	}
}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Close(ctx) // the session, and with it the lock, ends either way
}
