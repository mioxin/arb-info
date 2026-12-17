// Package notify is the notifier process (docs/contracts/v1/README.md,
// "Notifier"): a single elected leader consumes the lifecycle stream on its
// own durable through the shared fenced-offset transaction, evaluates the
// alert rules on the engine's results, and writes deliveries to a
// PostgreSQL outbox.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/service"
	"github.com/mioxin/arb-info/internal/signals"
)

// Stats are the process counters shown on /status.
type Stats struct {
	Terms        atomic.Int64
	StalePeriods atomic.Int64
	Committed    atomic.Int64
	// ReplayGuarded counts upserts that the revision guard stopped for at
	// least one rule.
	ReplayGuarded       atomic.Int64
	ExpiredSkipped      atomic.Int64
	SuppressedCrossings atomic.Int64
	Inserted            atomic.Int64
	RefreshRequests     atomic.Int64
}

// Notifier is the running notifier process.
type Notifier struct {
	cfg     Config
	pool    *pgxpool.Pool
	nc      *nats.Conn
	js      jetstream.JetStream
	elector *Elector
	cache   *ruleCache
	refresh *signals.Refresher
	stats   Stats
	logger  *slog.Logger

	// wake signals the outbox after a commit that changed a delivery.
	wake chan struct{}
	// durable is the bound consumer while this process leads.
	durable atomic.Pointer[jetstream.Consumer]
	// counts serves /status.
	counts deliveryCounts
}

// App builds the notifier command from its environment.
func App(ctx context.Context) (service.App, error) {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		return service.App{}, err
	}
	n, err := New(ctx, cfg)
	if err != nil {
		return service.App{}, err
	}
	return service.App{Status: n.Status(), Ready: n.Ready, Run: n.Run, Close: n.Close}, nil
}

// New connects PostgreSQL and NATS.
func New(ctx context.Context, cfg Config) (_ *Notifier, err error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	n := &Notifier{cfg: cfg, logger: logger, wake: make(chan struct{}, 1)}
	defer func() {
		if err != nil {
			n.Close()
		}
	}()
	if n.pool, err = openPool(ctx, cfg); err != nil {
		return nil, err
	}
	if n.nc, err = nats.Connect(cfg.NATSURL, nats.Name("arb-notifier"), nats.MaxReconnects(-1)); err != nil {
		return nil, fmt.Errorf("notify: connect NATS: %w", err)
	}
	if n.js, err = jetstream.New(n.nc); err != nil {
		return nil, err
	}
	n.elector = NewElector(n.pool.Config().ConnConfig, &n.stats, logger)
	if n.refresh, err = signals.NewRefresher(n.nc, n.elector.Leading, logger); err != nil {
		return nil, err
	}
	n.cache = newRuleCache(notifydb.New(n.pool), logger)
	return n, nil
}

// openPool connects the notifier's pool. Every session carries the role's
// session timeouts, with a statement timeout of AckWait/3, and short TCP
// keepalives.
func openPool(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(cfg.PostgresDSN)
	if err != nil {
		return nil, errors.New("notify: invalid PostgreSQL DSN")
	}
	pcfg.MaxConns = 4
	cc := pcfg.ConnConfig
	cc.DialFunc = keepAliveDial()
	cc.RuntimeParams["application_name"] = "arb-notifier"
	cc.RuntimeParams["idle_in_transaction_session_timeout"] = maxAttempt.String()
	cc.RuntimeParams["statement_timeout"] = strconv.FormatInt((cfg.AckWait / 3).Milliseconds(), 10)
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("notify: postgres: %w", err)
	}
	return pool, nil
}

// Run campaigns for leadership until ctx ends; standbys keep campaigning.
func (n *Notifier) Run(ctx context.Context) error { return n.elector.Run(ctx, n.lead) }

// lead runs one leadership term: the consumer, the outbox loop and the
// rule cache, all stopped and waited for when the term ends.
func (n *Notifier) lead(ctx context.Context, lease *Lease) error {
	durable, err := BindConsumer(ctx, n.js, n.cfg.AckWait)
	if err != nil {
		return err
	}
	if err := n.cache.load(ctx); err != nil {
		return fmt.Errorf("notify: load rules: %w", err)
	}
	cons, err := newConsumer(n.pool, lease, n.cache, &n.stats, n.signalOutbox, n.refresh.Request, n.logger)
	if err != nil {
		return err
	}
	n.durable.Store(&durable)
	defer n.durable.Store(nil)
	box := &outbox{q: notifydb.New(n.pool), lease: lease, wake: n.wake, now: time.Now, logger: n.logger}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { n.cache.run(gctx, cacheReload); return nil })
	g.Go(func() error { return box.run(gctx) })
	g.Go(func() error {
		err := signals.Consume(gctx, durable, signals.ConsumeConfig{
			Prefetch: 1, RetryMin: 100 * time.Millisecond, RetryMax: 5 * time.Second,
			AckWait: n.cfg.AckWait, Logger: n.logger.With("consumer", ConsumerName),
		}, cons.Handle)
		if err == nil && gctx.Err() == nil {
			err = errors.New("notify: consumer stopped")
		}
		return err
	})
	err = g.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// signalOutbox wakes the outbox loop without blocking; one pending wake is
// enough, the loop handles every due delivery.
func (n *Notifier) signalOutbox() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// BindConsumer binds the notifier durable, creating it only when it is
// missing. An existing durable is never updated, so one an operator
// recreated (for example from an earlier start sequence) keeps its
// delivery policy. Its delivery settings must still be the ones the
// process depends on: the in-order fenced consumer needs one pending
// message over every lifecycle subject with explicit acks, and the
// statement timeout, the attempt timeout and the failover bound are
// derived from CONSUMER_ACK_WAIT. A mismatch is refused, never repaired.
func BindConsumer(ctx context.Context, js jetstream.JetStream, ackWait time.Duration) (jetstream.Consumer, error) {
	want := signals.ConsumerConfig(ConsumerName, ackWait)
	c, err := js.Consumer(ctx, signals.StreamName, ConsumerName)
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		c, err = js.CreateConsumer(ctx, signals.StreamName, want)
	}
	if err != nil {
		return nil, fmt.Errorf("notify: bind consumer %s: %w", ConsumerName, err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("notify: bind consumer %s: %w", ConsumerName, err)
	}
	if err := checkConsumer(info.Config, want); err != nil {
		return nil, fmt.Errorf("notify: durable %s/%s: %w; remove it (nats consumer rm %[1]s %[2]s) and the notifier recreates it",
			signals.StreamName, ConsumerName, err)
	}
	return c, nil
}

// checkConsumer compares the delivery settings of a bound durable with the
// ones the notifier creates.
func checkConsumer(got, want jetstream.ConsumerConfig) error {
	switch {
	case got.AckPolicy != want.AckPolicy:
		return fmt.Errorf("ack policy %s, want %s", got.AckPolicy, want.AckPolicy)
	case got.MaxAckPending != want.MaxAckPending:
		return fmt.Errorf("max ack pending %d, want %d", got.MaxAckPending, want.MaxAckPending)
	case got.AckWait != want.AckWait:
		return fmt.Errorf("ack wait %s, want CONSUMER_ACK_WAIT %s", got.AckWait, want.AckWait)
	case !sameSubjects(got, want):
		return fmt.Errorf("filter subjects %q, want %q", subjects(got), want.FilterSubjects)
	}
	return nil
}

func subjects(c jetstream.ConsumerConfig) []string {
	if c.FilterSubject != "" {
		return append([]string{c.FilterSubject}, c.FilterSubjects...)
	}
	return c.FilterSubjects
}

func sameSubjects(got, want jetstream.ConsumerConfig) bool {
	a, b := slices.Clone(subjects(got)), slices.Clone(want.FilterSubjects)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// Ready reports whether PostgreSQL is reachable, on the leader and on a
// standby alike.
func (n *Notifier) Ready() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return n.pool.Ping(ctx) == nil
}

// status is the /status document.
type status struct {
	Role                string           `json:"role"`
	Terms               int64            `json:"leader_terms"`
	StalePeriods        int64            `json:"leader_stale_periods"`
	ConsumerSeq         *int64           `json:"consumer_seq"`
	ConsumerPending     *uint64          `json:"consumer_pending"`
	Committed           int64            `json:"messages_committed"`
	ReplayGuarded       int64            `json:"replay_guarded"`
	ExpiredSkipped      int64            `json:"expired_skipped"`
	SuppressedCrossings int64            `json:"suppressed_crossings"`
	Inserted            int64            `json:"deliveries_inserted"`
	RefreshRequests     int64            `json:"refresh_requests"`
	FencedCount         *int64           `json:"fenced_count"`
	Deliveries          map[string]int64 `json:"deliveries"`
	OldestDueAgeMS      *int64           `json:"oldest_due_age_ms"`
	Database            string           `json:"database"`
}

// Status serves the process view: role, consumer position and lag,
// counters, and deliveries per state (refreshed at most every countsFor).
// Database figures are null while PostgreSQL is unreachable. The handler
// is unauthenticated and served on the service port only: keep it off the
// public ingress.
func (n *Notifier) Status() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		s := status{
			Role: "standby", Terms: n.stats.Terms.Load(), StalePeriods: n.stats.StalePeriods.Load(),
			Committed: n.stats.Committed.Load(), ReplayGuarded: n.stats.ReplayGuarded.Load(),
			ExpiredSkipped: n.stats.ExpiredSkipped.Load(), SuppressedCrossings: n.stats.SuppressedCrossings.Load(),
			Inserted: n.stats.Inserted.Load(), RefreshRequests: n.stats.RefreshRequests.Load(),
			Database: "ok",
		}
		if n.elector.Leading() {
			s.Role = "leader"
		}
		if d := n.durable.Load(); d != nil {
			if info, err := (*d).Info(ctx); err == nil {
				s.ConsumerPending = &info.NumPending
			}
		}
		if err := n.dbStatus(ctx, &s); err != nil {
			s.Database = "unavailable"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s)
	})
}

func (n *Notifier) dbStatus(ctx context.Context, s *status) error {
	q := notifydb.New(n.pool)
	seq, err := q.StoredOffset(ctx, ConsumerName)
	switch {
	case err == nil:
		s.ConsumerSeq = &seq
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	fenced, err := q.FencedTotal(ctx)
	if err != nil {
		return err
	}
	s.FencedCount = &fenced
	if s.Deliveries, err = n.counts.get(ctx, q); err != nil {
		return err
	}
	age, err := q.OldestDue(ctx)
	if err != nil {
		return err
	}
	s.OldestDueAgeMS = &age
	return nil
}

// countsFor is how long /status reuses the per-state delivery counts: they
// scan the 30-day delivery log, so frequent polling must not repeat that.
const countsFor = 5 * time.Second

// deliveryCounts caches the per-state delivery counts for /status.
type deliveryCounts struct {
	mu     sync.Mutex
	at     time.Time
	counts map[string]int64
}

func (c *deliveryCounts) get(ctx context.Context, q *notifydb.Queries) (map[string]int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts != nil && time.Since(c.at) < countsFor {
		return c.counts, nil
	}
	rows, err := q.DeliveryCounts(ctx)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(rows))
	for _, r := range rows {
		counts[r.State] = r.Deliveries
	}
	c.counts, c.at = counts, time.Now()
	return counts, nil
}

// Close releases the connections.
func (n *Notifier) Close() {
	if n.nc != nil {
		n.nc.Close()
	}
	if n.pool != nil {
		n.pool.Close()
	}
}
