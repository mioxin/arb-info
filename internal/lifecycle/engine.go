// Package lifecycle composes the stage 6 runtime of the two commands: the
// engine side (engine host, JetStream publisher, history and projection
// consumers) and the API side (projection mirror behind REST and WS).
package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/enginehost"
	"github.com/mioxin/arb-info/internal/history"
	"github.com/mioxin/arb-info/internal/projection"
	"github.com/mioxin/arb-info/internal/signals"
	"github.com/mioxin/arb-info/internal/topology"
)

// BookSubject carries normalized book states on NATS Core until stage 8
// adds the partitioned market-data transport.
const BookSubject = "book.state.v1.*"

// Durable consumer names.
const (
	HistoryConsumer    = "history"
	ProjectionConsumer = "projection"
)

// EngineOptions configures the engine runtime. Zero durations take the
// defaults of the accepted design.
type EngineOptions struct {
	NATSURL     string
	PostgresDSN string
	RedisURL    string
	Topology    topology.Config
	// Epoch identifies this process in episode IDs; random when empty.
	Epoch string
	// AckWait is the consumers' redelivery delay (30 s).
	AckWait time.Duration
	// Sweep is the engines' withdrawal-on-silence tick (250 ms).
	Sweep time.Duration
	// Retention is the history retention (30 days).
	Retention time.Duration
	// AbandonOnce names a consumer that stops once, without acknowledging,
	// right after committing its first message: the crash-before-ack hook
	// of the lifecycle acceptance. Never set in production.
	AbandonOnce string
	Logger      *slog.Logger
}

func (o *EngineOptions) defaults() error {
	switch {
	case o.NATSURL == "" || o.PostgresDSN == "" || o.RedisURL == "":
		return errors.New("lifecycle: NATS, PostgreSQL and Redis URLs are required")
	case o.AbandonOnce != "" && o.AbandonOnce != HistoryConsumer && o.AbandonOnce != ProjectionConsumer:
		return fmt.Errorf("lifecycle: unknown consumer %q to abandon", o.AbandonOnce)
	}
	if o.Epoch == "" {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		o.Epoch = hex.EncodeToString(b[:])
	}
	if o.AckWait <= 0 {
		o.AckWait = 30 * time.Second
	}
	if o.Sweep <= 0 {
		o.Sweep = 250 * time.Millisecond
	}
	if o.Retention <= 0 {
		o.Retention = 30 * 24 * time.Hour
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.AbandonOnce != "" {
		o.Logger.Warn("QA hook active: the consumer will stop once without acknowledging", "consumer", o.AbandonOnce)
	}
	return nil
}

// Engine is the running engine side.
type Engine struct {
	opts      EngineOptions
	pubConn   *nats.Conn
	subConn   *nats.Conn
	js        jetstream.JetStream
	pool      *pgxpool.Pool
	rdb       *redis.Client
	publisher *signals.Publisher
	host      *enginehost.Host
	history   *history.Writer
	proj      *projection.Writer
	ready     atomic.Bool

	lossMu     sync.Mutex
	losses     chan signals.LossInterval
	lossClosed bool
}

// NewEngine connects the dependencies and builds the components. The
// caller runs it with Run and releases it with Close.
func NewEngine(ctx context.Context, opts EngineOptions) (_ *Engine, err error) {
	if err := opts.defaults(); err != nil {
		return nil, err
	}
	e := &Engine{opts: opts, losses: make(chan signals.LossInterval, 64)}
	defer func() {
		if err != nil {
			e.Close()
		}
	}()
	log := opts.Logger
	clock := func() int64 { return time.Now().UnixMilli() }

	// The publisher connection drops instead of buffering during an
	// outage: a late replay would only deliver superseded revisions.
	if e.pubConn, err = nats.Connect(opts.NATSURL, nats.Name("arbitrage-engine-publisher"),
		nats.ReconnectBufSize(-1), nats.MaxReconnects(-1)); err != nil {
		return nil, fmt.Errorf("lifecycle: connect publisher: %w", err)
	}
	if e.subConn, err = nats.Connect(opts.NATSURL, nats.Name("arbitrage-engine"), nats.MaxReconnects(-1)); err != nil {
		return nil, fmt.Errorf("lifecycle: connect consumers: %w", err)
	}
	pubJS, err := jetstream.New(e.pubConn, jetstream.WithPublishAsyncMaxPending(256))
	if err != nil {
		return nil, err
	}
	if e.js, err = jetstream.New(e.subConn); err != nil {
		return nil, err
	}
	if _, err := signals.EnsureStream(ctx, e.js, signals.DefaultStreamConfig()); err != nil {
		return nil, err
	}

	if e.pool, err = pgxpool.New(ctx, opts.PostgresDSN); err != nil {
		return nil, fmt.Errorf("lifecycle: postgres: %w", err)
	}
	if e.history, err = history.NewWriter(e.pool, HistoryConsumer, history.DefaultMateriality(), log); err != nil {
		return nil, err
	}

	ropts, err := redis.ParseURL(opts.RedisURL)
	if err != nil {
		return nil, errors.New("lifecycle: invalid Redis URL")
	}
	e.rdb = redis.NewClient(ropts)
	store, err := projection.NewRedis(e.rdb, projection.RedisConfig{
		FenceTTL: 2 * signals.DefaultStreamConfig().MaxAge, LogLength: 10_000,
	})
	if err != nil {
		return nil, err
	}

	if e.publisher, err = signals.NewPublisher(pubJS, signals.PublisherConfig{
		QueueSize: 1024, StallWait: 200 * time.Millisecond, Clock: clock, Logger: log,
		OnLoss: e.queueLoss,
	}); err != nil {
		return nil, err
	}
	instances, err := opts.Topology.Instances(opts.Epoch, clock)
	if err != nil {
		return nil, err
	}
	if e.host, err = enginehost.New(enginehost.Config{
		Instances: instances, Sink: e.publisher, Sweep: opts.Sweep, BookBuffer: 1024, Logger: log,
	}); err != nil {
		return nil, err
	}
	// The writer may request a refresh before the host runs: requests
	// coalesce in a buffered channel the host reads once it starts.
	if e.proj, err = projection.NewWriter(store, e.host.RequestRefresh, log); err != nil {
		return nil, err
	}
	log.Info("engine runtime ready", "epoch", opts.Epoch, "engines", len(instances))
	return e, nil
}

// Ready reports whether every component is running.
func (e *Engine) Ready() bool { return e.ready.Load() }

type consumerRun struct {
	name   string
	cons   jetstream.Consumer
	handle signals.Handler
}

// Run runs every component until ctx ends or one of them fails. Shutdown
// order: the engines stop, the publisher sends what is still queued, and
// the open publish gap is written to history before Run returns.
func (e *Engine) Run(ctx context.Context) error {
	log := e.opts.Logger
	// Everything that can fail is set up before any goroutine starts.
	var consumers []consumerRun
	for _, c := range []consumerRun{
		{name: HistoryConsumer, handle: e.history.Handle},
		{name: ProjectionConsumer, handle: e.proj.Handle},
	} {
		var err error
		if c.cons, err = e.js.CreateOrUpdateConsumer(ctx, signals.StreamName, signals.ConsumerConfig(c.name, e.opts.AckWait)); err != nil {
			return fmt.Errorf("lifecycle: consumer %s: %w", c.name, err)
		}
		if e.opts.AbandonOnce == c.name {
			c.handle = abandonOnce(c.handle)
		}
		consumers = append(consumers, c)
	}
	sub, err := e.subConn.Subscribe(BookSubject, func(m *nats.Msg) {
		var st book.State
		if err := json.Unmarshal(m.Data, &st); err != nil {
			log.Warn("book state rejected", "subject", m.Subject, "error", err)
			return
		}
		e.host.Book(st)
	})
	if err != nil {
		return fmt.Errorf("lifecycle: subscribe books: %w", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	lossesDone := make(chan struct{})
	go func() { defer close(lossesDone); e.recordLosses() }()
	pubCtx, stopPublisher := context.WithCancel(context.WithoutCancel(ctx))
	pubDone := make(chan error, 1)
	go func() { pubDone <- e.publisher.Run(pubCtx, 2*time.Second) }()

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return e.host.Run(gctx) })
	for _, c := range consumers {
		g.Go(func() error {
			if c.name == ProjectionConsumer {
				// Redis may be down: publication and history run meanwhile.
				if err := e.proj.Start(gctx, time.Second); err != nil {
					return err
				}
				g.Go(func() error {
					e.proj.RunMaintenance(gctx, time.Second, func() int64 { return time.Now().UnixMilli() })
					return nil
				})
			}
			return signals.Consume(gctx, c.cons, signals.ConsumeConfig{
				Prefetch: 1, RetryMin: 100 * time.Millisecond, RetryMax: 5 * time.Second, Logger: log.With("consumer", c.name),
			}, c.handle)
		})
	}
	g.Go(func() error { e.pruneHistory(gctx); return nil })
	g.Go(func() error { e.report(gctx, consumers, 30*time.Second); return nil })
	e.ready.Store(true)
	err = g.Wait()
	e.ready.Store(false)

	stopPublisher()
	pubErr := <-pubDone
	e.closeLosses()
	<-lossesDone
	return errors.Join(err, pubErr)
}

// queueLoss hands a publish gap to the history writer without blocking
// the publisher.
func (e *Engine) queueLoss(l signals.LossInterval) {
	e.lossMu.Lock()
	defer e.lossMu.Unlock()
	if e.lossClosed {
		e.opts.Logger.Error("publish gap after shutdown not recorded", "from_ms", l.FromMS, "to_ms", l.ToMS, "lost", l.Count)
		return
	}
	select {
	case e.losses <- l:
	default:
		e.opts.Logger.Error("publish gap not recorded: loss queue full", "from_ms", l.FromMS, "to_ms", l.ToMS, "lost", l.Count)
	}
}

func (e *Engine) closeLosses() {
	e.lossMu.Lock()
	defer e.lossMu.Unlock()
	e.lossClosed = true
	close(e.losses)
}

// recordLosses writes publish gaps until the loss queue is closed.
func (e *Engine) recordLosses() {
	for l := range e.losses {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := e.history.RecordPublishLoss(ctx, l.FromMS, l.ToMS, l.Count); err != nil {
			e.opts.Logger.Error("publish gap not recorded", "from_ms", l.FromMS, "to_ms", l.ToMS, "lost", l.Count, "error", err)
		}
		cancel()
	}
}

// pruneHistory enforces the history retention every ten minutes.
func (e *Engine) pruneHistory(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := e.history.Prune(ctx, time.Now().Add(-e.opts.Retention), 1000)
			if err != nil && ctx.Err() == nil {
				e.opts.Logger.Warn("history prune failed", "deleted", n, "error", err)
			}
		}
	}
}

// report logs the runtime counters and consumer backlogs until stage 7
// exports them as metrics. A projection backlog delays every signal and
// can make them expire before they are served.
func (e *Engine) report(ctx context.Context, consumers []consumerRun, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		attrs := []any{"publisher", e.publisher.Stats().String(), "dropped_books", e.host.DroppedBooks()}
		backlog := false
		for _, c := range consumers {
			info, err := c.cons.Info(ctx)
			if err != nil {
				attrs = append(attrs, c.name+"_pending", "unknown")
				continue
			}
			attrs = append(attrs, c.name+"_pending", info.NumPending)
			backlog = backlog || info.NumPending > 100
		}
		if backlog {
			e.opts.Logger.Warn("engine runtime backlog", attrs...)
		} else {
			e.opts.Logger.Info("engine runtime", attrs...)
		}
	}
}

// Close releases the connections.
func (e *Engine) Close() {
	if e.pubConn != nil {
		_ = e.pubConn.Drain()
	}
	if e.subConn != nil {
		e.subConn.Close()
	}
	if e.rdb != nil {
		_ = e.rdb.Close()
	}
	if e.pool != nil {
		e.pool.Close()
	}
}

// abandonOnce wraps a handler so the first committed message is left
// unacknowledged and the consumer stops, as if the process crashed.
func abandonOnce(next signals.Handler) signals.Handler {
	var done atomic.Bool
	return func(ctx context.Context, ev signals.Event, d signals.Delivery) error {
		if err := next(ctx, ev, d); err != nil {
			return err
		}
		if done.CompareAndSwap(false, true) {
			return signals.ErrAbandon
		}
		return nil
	}
}
