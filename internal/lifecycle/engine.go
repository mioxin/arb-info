// Package lifecycle composes the runtime of the two commands: the engine
// side (ownership supervisor, engine host, JetStream publisher, history and
// projection consumers) and the API side (projection mirror behind REST
// and WS).
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/enginehost"
	"github.com/mioxin/arb-info/internal/history"
	"github.com/mioxin/arb-info/internal/metrics"
	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/partition"
	"github.com/mioxin/arb-info/internal/projection"
	"github.com/mioxin/arb-info/internal/signals"
	"github.com/mioxin/arb-info/internal/topology"
)

// BookSubjectPrefix heads the subject of a partition's normalized book
// states on NATS Core: book.state.v1.<partition>.
const BookSubjectPrefix = "book.state.v1."

// Durable consumer names.
const (
	HistoryConsumer    = "history"
	ProjectionConsumer = "projection"
)

// DefaultInstance names the engine when no partitions file assigns the
// work: it then owns every asset and the consumer role.
const DefaultInstance = "engine"

// EngineOptions configures the engine runtime. Zero durations take the
// defaults of the accepted design.
type EngineOptions struct {
	NATSURL string
	// NATSSeed is the key of the NATS user engine.
	NATSSeed    string
	PostgresDSN string
	RedisURL    string
	Topology    topology.Config
	// Instance is this process's name in the ownership rows.
	Instance string
	// Partitions assigns assets and the consumer role to instances; the
	// zero value gives everything to Instance.
	Partitions partition.File
	// AckWait is the consumers' redelivery delay (30 s); a third of it
	// bounds each handling attempt.
	AckWait time.Duration
	// Sweep is the engines' withdrawal-on-silence tick (250 ms).
	Sweep time.Duration
	// Retention is the history retention (7 days).
	Retention time.Duration
	// Poll is the ownership poll interval (1 s).
	Poll time.Duration
	// Grace is OWNERSHIP_GRACE (60 s).
	Grace time.Duration
	// AbandonOnce names a consumer that stops once, without acknowledging,
	// right after committing its first message: the crash-before-ack hook
	// of the lifecycle acceptance. Never set in production.
	AbandonOnce string
	// DelayPartition, "<partition>:<duration>", holds that partition's
	// mutations back before publishing them: the reordering hook of the
	// coverage acceptance (enginehost.DelayPartition). Never set in
	// production.
	DelayPartition string
	Logger         *slog.Logger

	// delayed and delay are DelayPartition, parsed by defaults.
	delayed string
	delay   time.Duration
}

func (o *EngineOptions) defaults() error {
	switch {
	case o.NATSURL == "" || o.PostgresDSN == "" || o.RedisURL == "":
		return errors.New("lifecycle: NATS, PostgreSQL and Redis URLs are required")
	case o.NATSSeed == "":
		return errors.New("lifecycle: NATS_NKEY_SEED is required")
	case o.AbandonOnce != "" && o.AbandonOnce != HistoryConsumer && o.AbandonOnce != ProjectionConsumer:
		return fmt.Errorf("lifecycle: unknown consumer %q to abandon", o.AbandonOnce)
	}
	if o.Instance == "" {
		o.Instance = DefaultInstance
	}
	if o.Partitions.Consumers == "" && len(o.Partitions.Assets) == 0 {
		o.Partitions = partition.File{Consumers: o.Instance, Assets: map[string]string{}}
		for _, a := range o.Topology.Assets {
			o.Partitions.Assets[a.AssetID] = o.Instance
		}
	}
	setDefault(&o.AckWait, 30*time.Second)
	setDefault(&o.Sweep, 250*time.Millisecond)
	setDefault(&o.Retention, 7*24*time.Hour)
	setDefault(&o.Poll, time.Second)
	setDefault(&o.Grace, 60*time.Second)
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.AbandonOnce != "" {
		o.Logger.Warn("QA hook active: the consumer will stop once without acknowledging", "consumer", o.AbandonOnce)
	}
	if o.DelayPartition != "" {
		var err error
		if o.delayed, o.delay, err = enginehost.ParseDelay(o.DelayPartition); err != nil {
			return fmt.Errorf("lifecycle: %w", err)
		}
		if !o.inTopology(o.delayed) {
			return fmt.Errorf("lifecycle: delay partition %q is not in the topology", o.delayed)
		}
		o.Logger.Warn("QA hook active: the partition's mutations are published late", "partition", o.delayed, "delay", o.delay)
	}
	return nil
}

// inTopology reports whether a partition token belongs to a topology asset.
func (o *EngineOptions) inTopology(p string) bool {
	for _, a := range o.Topology.Assets {
		if q, err := signals.Partition(a.AssetID); err == nil && q == p {
			return true
		}
	}
	return false
}

func setDefault(d *time.Duration, v time.Duration) {
	if *d <= 0 {
		*d = v
	}
}

// Engine is the running engine side.
type Engine struct {
	opts      EngineOptions
	pubConn   *natsconn.Conn
	subConn   *natsconn.Conn
	js        jetstream.JetStream
	pool      *pgxpool.Pool
	rdb       *redis.Client
	store     *projection.Redis
	publisher *signals.Publisher
	host      *enginehost.Host
	history   *history.Writer
	proj      *projection.Writer
	super     *Supervisor
	assets    map[string]string // partition -> asset ID
	diffs     []partition.Diff
	running   atomic.Bool

	// Owned by the supervisor goroutine (the servant methods).
	books     map[string]*nats.Subscription
	consumers consumerGate

	refresh *signals.Refresher

	pending       *prometheus.GaugeVec // set by reportConsumers
	pruneFailures prometheus.Counter

	lossMu     sync.Mutex
	losses     chan signals.LossInterval
	lossClosed bool
}

// NewEngine connects the dependencies, seeds the ownership rows and builds
// the components. The caller runs it with Run and releases it with Close.
func NewEngine(ctx context.Context, opts EngineOptions) (_ *Engine, err error) {
	if err := opts.defaults(); err != nil {
		return nil, err
	}
	e := &Engine{
		opts: opts, losses: make(chan signals.LossInterval, 64),
		assets: map[string]string{}, books: map[string]*nats.Subscription{},
		pending: prometheus.NewGaugeVec(metrics.ConsumerPendingOpts, []string{"consumer"}),
		pruneFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "arb_history_prune_failures_total",
			Help: "Failed attempts to delete signal history past its retention.",
		}),
	}
	defer func() {
		if err != nil {
			e.Close()
		}
	}()
	log := opts.Logger
	clock := func() int64 { return time.Now().UnixMilli() }

	owners, err := e.ownersFromFile()
	if err != nil {
		return nil, err
	}

	// The publisher connection drops instead of buffering during an
	// outage: a late replay would only deliver superseded revisions.
	login := natsconn.Login{User: natsconn.Engine, Seed: opts.NATSSeed}
	if e.pubConn, err = natsconn.Connect(ctx, opts.NATSURL, login, nats.Name("engine-publisher"), nats.ReconnectBufSize(-1)); err != nil {
		return nil, fmt.Errorf("lifecycle: connect publisher: %w", err)
	}
	if e.subConn, err = natsconn.Connect(ctx, opts.NATSURL, login, nats.Name("engine-consumers")); err != nil {
		return nil, fmt.Errorf("lifecycle: connect consumers: %w", err)
	}
	if e.refresh, err = signals.NewRefresher(e.subConn, e.running.Load, log); err != nil {
		return nil, err
	}
	pubJS, err := jetstream.New(e.pubConn.Conn, jetstream.WithPublishAsyncMaxPending(256))
	if err != nil {
		return nil, err
	}
	if e.js, err = jetstream.New(e.subConn.Conn); err != nil {
		return nil, err
	}
	if _, err := signals.EnsureStream(ctx, e.js, signals.DefaultStreamConfig()); err != nil {
		return nil, err
	}

	if e.pool, err = pgxpool.New(ctx, opts.PostgresDSN); err != nil {
		return nil, fmt.Errorf("lifecycle: postgres: %w", err)
	}
	// Seeding needs PostgreSQL at start: serving without ownership rows
	// would risk two writers (docs/decisions/partitions.md).
	owner := partition.NewStore(e.pool)
	if e.diffs, err = owner.Seed(ctx, owners); err != nil {
		return nil, err
	}
	for _, d := range e.diffs {
		log.Warn("partitions file differs from the stored owner", "partition", d.Partition, "file_owner", d.File, "stored_owner", d.Stored)
	}
	if e.history, err = history.NewWriter(e.pool, HistoryConsumer, history.DefaultMateriality(), log); err != nil {
		return nil, err
	}
	// A history gap or a dropped newer-epoch mutation means a lost marker:
	// every owner re-asserts.
	e.history.RequestRefresh = e.refresh.Request

	ropts, err := redis.ParseURL(opts.RedisURL)
	if err != nil {
		return nil, errors.New("lifecycle: invalid Redis URL")
	}
	e.rdb = redis.NewClient(ropts)
	if e.store, err = projection.NewRedis(e.rdb, projection.RedisConfig{
		FenceTTL: 2 * signals.DefaultStreamConfig().MaxAge, LogLength: 10_000,
	}); err != nil {
		return nil, err
	}

	if e.publisher, err = signals.NewPublisher(pubJS, signals.PublisherConfig{
		QueueSize: 1024, StallWait: 200 * time.Millisecond, Clock: clock, Logger: log,
		OnLoss: e.queueLoss,
	}); err != nil {
		return nil, err
	}
	var sink enginehost.Sink = e.publisher
	if opts.delayed != "" {
		if sink, err = enginehost.DelayPartition(sink, opts.delayed, opts.delay, log); err != nil {
			return nil, err
		}
	}
	if e.host, err = enginehost.New(enginehost.Config{
		Sink: sink, Sweep: opts.Sweep, Logger: log,
	}); err != nil {
		return nil, err
	}
	// A projection gap or a new projection epoch concerns every engine,
	// not only the consumer host's own partitions.
	if e.proj, err = projection.NewWriter(e.store, e.refresh.Request, log); err != nil {
		return nil, err
	}
	session, err := partition.NewSession()
	if err != nil {
		return nil, err
	}
	e.super = NewSupervisor(SupervisorConfig{
		Instance: opts.Instance, Session: session, Store: owner, Servant: e,
		Poll: opts.Poll, Grace: opts.Grace, AttemptTimeout: opts.AckWait / 3,
		QueryTimeout: time.Second, Logger: log,
	})
	log.Info("engine runtime ready", "instance", opts.Instance, "session", prefix(session))
	return e, nil
}

// ownersFromFile validates the partitions file against the topology and
// indexes the assets by partition.
func (e *Engine) ownersFromFile() (map[string]string, error) {
	ids := make([]string, 0, len(e.opts.Topology.Assets))
	for _, a := range e.opts.Topology.Assets {
		ids = append(ids, a.AssetID)
		p, err := signals.Partition(a.AssetID)
		if err != nil {
			return nil, err
		}
		e.assets[p] = a.AssetID
	}
	if err := e.opts.Partitions.Covers(ids); err != nil {
		return nil, fmt.Errorf("lifecycle: %w", err)
	}
	owners, err := e.opts.Partitions.Owners()
	if err != nil {
		return nil, fmt.Errorf("lifecycle: partitions: %w", err)
	}
	return owners, nil
}

// Ready reports whether the runtime runs, hears NATS and serves every row it
// holds.
func (e *Engine) Ready() bool {
	return e.running.Load() && !e.pubConn.Deaf() && !e.subConn.Deaf() && e.super.Ready()
}

// Routes serves GET /v1/partitions: the rows this process holds, its
// session prefix, the last successful poll and the file/row differences.
func (e *Engine) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/partitions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Status
			Diffs []partition.Diff `json:"file_differences"`
		}{e.super.Status(), append([]partition.Diff{}, e.diffs...)})
	})
	return mux
}

// Run runs every component until ctx ends or one of them fails. Shutdown
// order: the supervisor stops the engines and the consumers, the
// publisher sends what is still queued, the open publish gap is written
// to history, and the rows of this session are freed.
func (e *Engine) Run(ctx context.Context) error {
	refreshSub, err := e.subConn.Subscribe(signals.RefreshSubject, func(*nats.Msg) { e.super.RequestRefresh() })
	if err != nil {
		return fmt.Errorf("lifecycle: subscribe refresh: %w", err)
	}
	defer func() { _ = refreshSub.Unsubscribe() }()

	lossesDone := make(chan struct{})
	go func() { defer close(lossesDone); e.recordLosses() }()
	pubCtx, stopPublisher := context.WithCancel(context.WithoutCancel(ctx))
	pubDone := make(chan error, 1)
	go func() { pubDone <- e.publisher.Run(pubCtx, 2*time.Second) }()

	g, gctx := errgroup.WithContext(ctx)
	runCtx, fail := context.WithCancelCause(gctx)
	defer fail(nil)
	e.consumers = consumerGate{parent: runCtx, fail: fail}
	// The supervisor stops the engines and the consumers before the host
	// ends, so no command waits on a stopped host.
	hostCtx, stopHost := context.WithCancel(context.WithoutCancel(runCtx))
	g.Go(func() error { return e.host.Run(hostCtx) })
	g.Go(func() error {
		defer stopHost()
		e.super.Run(runCtx)
		return context.Cause(runCtx)
	})
	g.Go(func() error { e.watchProjection(runCtx); return nil })
	g.Go(func() error { e.pruneHistory(runCtx); return nil })
	g.Go(func() error { e.report(runCtx, 30*time.Second); return nil })
	e.running.Store(true)
	err = g.Wait()
	e.running.Store(false)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		err = nil
	}

	stopPublisher()
	pubErr := <-pubDone
	e.closeLosses()
	<-lossesDone
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if rerr := e.super.Shutdown(rctx); rerr != nil {
		e.opts.Logger.Warn("ownership rows not released; the next process claims them", "error", rerr)
	}
	return errors.Join(err, pubErr)
}

// StartPartition implements servant: marker first, then fresh engines,
// then the partition's book subscription.
func (e *Engine) StartPartition(ctx context.Context, p string, epoch int64) error {
	asset, ok := e.assets[p]
	if !ok {
		return fmt.Errorf("lifecycle: partition %s is not in the topology", p)
	}
	ins, err := e.opts.Topology.InstancesFor(asset, signals.FormatEpoch(epoch), func() int64 { return time.Now().UnixMilli() })
	if err != nil {
		return err
	}
	if err := e.publishMarker(ctx, p, epoch); err != nil {
		return err
	}
	if err := e.host.Acquire(ctx, p, ins); err != nil {
		return err
	}
	sub, err := e.subConn.Subscribe(BookSubjectPrefix+p, func(m *nats.Msg) {
		var st book.State
		if err := json.Unmarshal(m.Data, &st); err != nil {
			e.opts.Logger.Warn("book state rejected", "subject", m.Subject, "error", err)
			return
		}
		e.host.Book(st)
	})
	if err != nil {
		_ = e.host.Release(ctx, p)
		return fmt.Errorf("lifecycle: subscribe books of %s: %w", p, err)
	}
	e.books[p] = sub
	return nil
}

// StopPartition implements servant. Mutations already queued in the
// publisher still go out; the consumers fence them by epoch.
func (e *Engine) StopPartition(ctx context.Context, p string) {
	if sub := e.books[p]; sub != nil {
		_ = sub.Unsubscribe()
		delete(e.books, p)
	}
	if err := e.host.Release(ctx, p); err != nil && !errors.Is(err, enginehost.ErrStopped) {
		e.opts.Logger.Warn("partition release failed", "partition", p, "error", err)
	}
}

// RefreshPartition implements servant: a new marker, then the republish.
func (e *Engine) RefreshPartition(ctx context.Context, p string, epoch int64) error {
	if err := e.publishMarker(ctx, p, epoch); err != nil {
		return err
	}
	return e.host.Refresh(ctx, p)
}

// publishMarker sends the epoch marker synchronously, outside the
// publisher queue, so it is in the stream before any mutation of the
// epoch.
func (e *Engine) publishMarker(ctx context.Context, p string, epoch int64) error {
	subject, id, data, err := signals.NewMarker(p, epoch, time.Now().UnixMilli()).Encode()
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := e.js.Publish(pctx, subject, data, jetstream.WithMsgID(id)); err != nil {
		return fmt.Errorf("lifecycle: publish epoch marker of %s: %w", p, err)
	}
	return nil
}

// watchProjection refreshes this engine's partitions when the projection
// epoch changes (a Redis restart), independently of NATS Core.
func (e *Engine) watchProjection(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last, seen := "", false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		epoch, _, err := e.store.Head(ctx)
		if err != nil && !errors.Is(err, projection.ErrNoEpoch) {
			continue
		}
		if seen && epoch != last && epoch != "" {
			e.opts.Logger.Info("projection epoch changed; refreshing partitions", "epoch", epoch)
			e.super.RequestRefresh()
		}
		last, seen = epoch, true
	}
}

// consumerGate tracks the pull of the history and projection consumers
// while this process holds the consumer role. The pull runs under a lease:
// it ends by itself when the supervisor stops renewing it, even while the
// supervisor loop is busy, so a cut-off process stops pulling within
// Grace + AttemptTimeout of its last successful poll.
type consumerGate struct {
	parent context.Context
	fail   context.CancelCauseFunc
	cancel context.CancelFunc
	lease  *time.Timer
	done   chan struct{}
}

// StartConsumers implements servant.
func (e *Engine) StartConsumers(ctx context.Context, lease time.Duration) bool {
	var runs []consumerRun
	for _, c := range []consumerRun{
		{name: HistoryConsumer, handle: e.history.Handle},
		{name: ProjectionConsumer, handle: e.proj.Handle},
	} {
		var err error
		if c.cons, err = e.js.CreateOrUpdateConsumer(ctx, signals.StreamName, signals.ConsumerConfig(c.name, e.opts.AckWait)); err != nil {
			e.opts.Logger.Warn("consumer not created; retrying at the next poll", "consumer", c.name, "error", err)
			return false
		}
		if e.opts.AbandonOnce == c.name {
			c.handle = abandonOnce(c.handle)
		}
		runs = append(runs, c)
	}
	g := &e.consumers
	cctx, cancel := context.WithCancel(g.parent)
	done := make(chan struct{})
	g.cancel, g.done = cancel, done
	// The first lease runs from the consumer start, a renewal from the
	// start of the poll that renews it: both end at most Grace after the
	// next heartbeat, which the takeover threshold relies on.
	g.lease = time.AfterFunc(lease, func() {
		e.opts.Logger.Warn("consumer lease expired; pull stopped")
		cancel()
	})
	go func() {
		defer close(done)
		if err := e.runConsumers(cctx, runs); err != nil {
			g.fail(err)
		}
	}()
	return true
}

// RenewConsumers implements servant.
func (e *Engine) RenewConsumers(lease time.Duration) bool {
	g := &e.consumers
	if g.lease == nil || !g.lease.Stop() {
		return false
	}
	g.lease.Reset(lease)
	return true
}

// ConsumersPulling implements servant.
func (e *Engine) ConsumersPulling() bool {
	g := &e.consumers
	if g.done == nil {
		return false
	}
	select {
	case <-g.done:
		return false
	default:
		return true
	}
}

// StopConsumers implements servant: it returns once the pull ended.
func (e *Engine) StopConsumers() {
	g := &e.consumers
	if g.done == nil {
		return
	}
	g.lease.Stop()
	g.cancel()
	<-g.done
	g.cancel, g.lease, g.done = nil, nil, nil
}

type consumerRun struct {
	name   string
	cons   jetstream.Consumer
	handle signals.Handler
}

// runConsumers pulls until ctx ends (nil) or a consumer fails.
func (e *Engine) runConsumers(ctx context.Context, runs []consumerRun) error {
	log := e.opts.Logger
	g, gctx := errgroup.WithContext(ctx)
	for _, c := range runs {
		g.Go(func() error {
			if c.name == ProjectionConsumer {
				// Redis may be down: history runs meanwhile.
				if err := e.proj.Start(gctx, time.Second); err != nil {
					return err
				}
				g.Go(func() error {
					e.proj.RunMaintenance(gctx, time.Second, func() int64 { return time.Now().UnixMilli() })
					return nil
				})
			}
			return signals.Consume(gctx, c.cons, signals.ConsumeConfig{
				Prefetch: 1, RetryMin: 100 * time.Millisecond, RetryMax: 5 * time.Second,
				AckWait: e.opts.AckWait, Conn: e.subConn, Reset: signals.ResetConsumer(e.js, c.name), Logger: log.With("consumer", c.name),
			}, c.handle)
		})
	}
	g.Go(func() error { e.reportConsumers(gctx, runs, 30*time.Second); return nil })
	err := g.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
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
				e.pruneFailures.Inc()
				e.opts.Logger.Warn("history prune failed", "deleted", n, "error", err)
			}
		}
	}
}

// report logs the engine-side counters, which are also metrics: the load
// runs read them from the log (cmd/load-verify).
func (e *Engine) report(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.opts.Logger.Info("engine runtime", "publisher", e.publisher.Stats().String(),
				"merged_books", e.host.MergedBooks(), "late_books", e.host.LateBooks())
		}
	}
}

// reportConsumers logs the consumer backlogs and keeps them for the
// metrics while this process holds the consumer role. A projection backlog
// delays every signal and can make them expire before they are served.
func (e *Engine) reportConsumers(ctx context.Context, runs []consumerRun, every time.Duration) {
	// Without the role, or without an answer, there is no series: an old
	// number would look healthy.
	defer e.pending.Reset()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		var attrs []any
		backlog := false
		for _, c := range runs {
			info, err := c.cons.Info(ctx)
			if err != nil {
				e.pending.DeleteLabelValues(c.name)
				attrs = append(attrs, c.name+"_pending", "unknown")
				continue
			}
			e.pending.WithLabelValues(c.name).Set(float64(info.NumPending))
			attrs = append(attrs, c.name+"_pending", info.NumPending)
			backlog = backlog || info.NumPending > 100
		}
		if backlog {
			e.opts.Logger.Warn("consumer backlog", attrs...)
		} else {
			e.opts.Logger.Info("consumers", attrs...)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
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
