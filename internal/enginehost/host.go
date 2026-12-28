// Package enginehost runs the engines of the partitions this process owns
// in one goroutine. It serializes the inputs an engine reacts to (book
// states, the sweep tick that withdraws signals on silence, refresh
// requests, and partition acquire/release commands) and hands each
// resulting mutation to a sink, normally the JetStream publisher. The
// engines themselves stay deterministic and single-threaded.
package enginehost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/metrics"
	"github.com/mioxin/arb-info/internal/topology"
)

// Sink receives every mutation with its subject partition.
type Sink interface {
	Publish(m engine.Mutation, partition string) error
}

// Config wires the host. Instances are acquired at construction; more
// partitions are acquired and released at runtime.
type Config struct {
	Instances []topology.Instance
	Sink      Sink
	Sweep     time.Duration
	Logger    *slog.Logger
}

type instance struct {
	topology.Instance
	engine *engine.Engine
	venues map[string]bool
}

// Host owns the engines.
type Host struct {
	cfg       Config
	instances []instance
	input     *input
	refresh   chan struct{}
	commands  chan command
	done      chan struct{}
	logger    *slog.Logger

	lateBooks atomic.Uint64
	bookDelay prometheus.Histogram
}

// New builds one engine per topology instance.
func New(cfg Config) (*Host, error) {
	switch {
	case cfg.Sink == nil:
		return nil, errors.New("enginehost: sink is required")
	case cfg.Sweep <= 0:
		return nil, errors.New("enginehost: sweep interval must be positive")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	h := &Host{
		cfg:      cfg,
		input:    newInput(),
		refresh:  make(chan struct{}, 1),
		commands: make(chan command),
		done:     make(chan struct{}),
		logger:   logger,
		bookDelay: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "arb_engine_book_delay_seconds",
			Help:    "Time from the receipt of a ready book in market-data until its signals were calculated.",
			Buckets: prometheus.DefBuckets,
		}),
	}
	ins, err := build(cfg.Instances)
	if err != nil {
		return nil, err
	}
	h.instances = ins
	return h, nil
}

// build creates fresh engines: empty books and no episodes.
func build(cfg []topology.Instance) ([]instance, error) {
	out := make([]instance, 0, len(cfg))
	for _, in := range cfg {
		eng, err := engine.New(in.Config)
		if err != nil {
			return nil, err
		}
		venues := map[string]bool{}
		for _, v := range in.Config.Venues {
			venues[v] = true
		}
		out = append(out, instance{Instance: in, engine: eng, venues: venues})
	}
	return out, nil
}

// command changes the set of served partitions, or refreshes one, inside
// the host goroutine.
type command struct {
	partition string
	acquire   []instance // nil for release and refresh
	release   bool
	done      chan struct{}
}

// Acquire starts serving a partition with fresh engines (a new ownership
// epoch), replacing any engines it had. Their books start empty, so the
// first re-announced book state of every venue is applied, never skipped
// as a duplicate. It returns once the host serves the partition.
func (h *Host) Acquire(ctx context.Context, partition string, ins []topology.Instance) error {
	built, err := build(ins)
	if err != nil {
		return err
	}
	for _, in := range built {
		if in.Partition != partition {
			return fmt.Errorf("enginehost: instance of partition %s acquired as %s", in.Partition, partition)
		}
	}
	return h.do(ctx, command{partition: partition, acquire: built})
}

// Release stops serving a partition. Mutations already handed to the sink
// stay queued there: the consumers fence them by epoch.
func (h *Host) Release(ctx context.Context, partition string) error {
	return h.do(ctx, command{partition: partition, release: true})
}

// Refresh asks the engines of one partition to republish their active
// signals.
func (h *Host) Refresh(ctx context.Context, partition string) error {
	return h.do(ctx, command{partition: partition})
}

// ErrStopped reports a command sent after Run returned.
var ErrStopped = errors.New("enginehost: host stopped")

func (h *Host) do(ctx context.Context, c command) error {
	c.done = make(chan struct{})
	select {
	case h.commands <- c:
	case <-h.done:
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Book hands one normalized book state to the engines without blocking. It
// replaces an older state of its market that still waits, but never hides
// an invalid book (see slot.put).
func (h *Host) Book(st book.State) { h.input.put(st) }

// MergedBooks counts book states that a newer one of their market replaced
// before the engines saw them.
func (h *Host) MergedBooks() uint64 { return h.input.mergedStates() }

// LateBooks counts ready book states that were already older than
// max_age_ms when an engine got them, so they gave no signal.
func (h *Host) LateBooks() uint64 { return h.lateBooks.Load() }

// Metrics are the host's collectors.
func (h *Host) Metrics() []prometheus.Collector {
	return []prometheus.Collector{
		h.bookDelay,
		metrics.Counter("arb_engine_merged_books_total", "Book states that a newer one replaced before the engines saw them.", nil,
			func() float64 { return float64(h.MergedBooks()) }),
		metrics.Counter("arb_engine_late_books_total", "Ready book states older than max_age_ms when an engine got them.", nil,
			func() float64 { return float64(h.LateBooks()) }),
	}
}

// RequestRefresh asks every engine to republish its active signals.
// Requests coalesce while one is pending.
func (h *Host) RequestRefresh() {
	select {
	case h.refresh <- struct{}{}:
	default:
	}
}

// Run processes inputs until ctx ends. Commands sent afterwards fail with
// ErrStopped. Run is called once.
func (h *Host) Run(ctx context.Context) error {
	defer close(h.done)
	ticker := time.NewTicker(h.cfg.Sweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-h.input.ready:
			if st, ok := h.input.take(); ok {
				h.apply(st)
			}
		case <-ticker.C:
			h.sweep()
		case <-h.refresh:
			h.refreshAll()
		case c := <-h.commands:
			h.run(c)
			close(c.done)
		}
	}
}

func (h *Host) run(c command) {
	switch {
	case c.acquire != nil || c.release:
		kept := h.instances[:0:0]
		for _, in := range h.instances {
			if in.Partition != c.partition {
				kept = append(kept, in)
			}
		}
		h.instances = append(kept, c.acquire...)
	default:
		for i := range h.instances {
			if in := &h.instances[i]; in.Partition == c.partition {
				h.refreshOne(in)
			}
		}
	}
}

func (h *Host) apply(st book.State) {
	late := false
	var clock func() int64 // set once an engine took the state
	for i := range h.instances {
		in := &h.instances[i]
		if st.BaseAssetID != in.AssetID || !in.venues[st.Venue] {
			continue
		}
		if in.engine.Holds(st) {
			continue // re-announced: nothing new, and old by nature
		}
		late = late || expired(st, in.Config)
		muts, err := in.engine.Apply(st)
		if err != nil {
			h.logger.Error("engine rejected book state", "venue", st.Venue, "asset", st.BaseAssetID, "error", err)
			continue
		}
		h.emit(in, muts)
		clock = in.Config.Clock
	}
	if late {
		h.lateBooks.Add(1)
	}
	// An invalid state carries the receive time of an older record.
	if clock != nil && st.Quality == book.QualityReady {
		h.bookDelay.Observe(metrics.Delay(st.ReceivedAtMS, clock()))
	}
}

// expired reports whether a ready state is too old to give a signal.
func expired(st book.State, cfg engine.Config) bool {
	return st.Quality == book.QualityReady && st.SourceTimeMS != nil && cfg.Clock()-*st.SourceTimeMS > cfg.MaxAgeMS
}

func (h *Host) sweep() {
	for i := range h.instances {
		in := &h.instances[i]
		h.emit(in, in.engine.Sweep(in.Config.Clock()))
	}
}

func (h *Host) refreshAll() {
	for i := range h.instances {
		h.refreshOne(&h.instances[i])
	}
}

func (h *Host) refreshOne(in *instance) {
	muts, err := in.engine.Refresh()
	if err != nil {
		h.logger.Error("engine refresh failed", "asset", in.AssetID, "pair", in.Venues, "view", in.View.Key(), "error", err)
		return
	}
	h.emit(in, muts)
}

func (h *Host) emit(in *instance, muts []engine.Mutation) {
	for _, m := range muts {
		if err := h.cfg.Sink.Publish(m, in.Partition); err != nil {
			h.logger.Error("mutation not published", "asset", in.AssetID, "error", err)
		}
	}
}
