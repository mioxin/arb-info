// Package enginehost runs every engine of the topology in one goroutine.
// It serializes the three inputs an engine reacts to (book states, the
// sweep tick that withdraws signals on silence, and refresh requests) and
// hands each resulting mutation to a sink, normally the JetStream
// publisher. The engines themselves stay deterministic and single-threaded.
package enginehost

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/topology"
)

// Sink receives every mutation with its subject partition.
type Sink interface {
	Publish(m engine.Mutation, partition string) error
}

// Config wires the host.
type Config struct {
	Instances  []topology.Instance
	Sink       Sink
	Sweep      time.Duration
	BookBuffer int
	Logger     *slog.Logger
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
	books     chan book.State
	refresh   chan struct{}
	logger    *slog.Logger

	droppedBooks atomic.Uint64
}

// New builds one engine per topology instance.
func New(cfg Config) (*Host, error) {
	switch {
	case len(cfg.Instances) == 0:
		return nil, errors.New("enginehost: no engine instances")
	case cfg.Sink == nil:
		return nil, errors.New("enginehost: sink is required")
	case cfg.Sweep <= 0 || cfg.BookBuffer <= 0:
		return nil, errors.New("enginehost: sweep interval and book buffer must be positive")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	h := &Host{
		cfg:     cfg,
		books:   make(chan book.State, cfg.BookBuffer),
		refresh: make(chan struct{}, 1),
		logger:  logger,
	}
	for _, in := range cfg.Instances {
		eng, err := engine.New(in.Config)
		if err != nil {
			return nil, err
		}
		venues := map[string]bool{}
		for _, v := range in.Config.Venues {
			venues[v] = true
		}
		h.instances = append(h.instances, instance{Instance: in, engine: eng, venues: venues})
	}
	return h, nil
}

// Book enqueues one normalized book state without blocking. A full buffer
// drops the state: books are re-announced, and a missing update can only
// age the affected signals until they are withdrawn.
func (h *Host) Book(st book.State) bool {
	select {
	case h.books <- st:
		return true
	default:
		h.droppedBooks.Add(1)
		return false
	}
}

// DroppedBooks counts book states refused because the buffer was full.
func (h *Host) DroppedBooks() uint64 { return h.droppedBooks.Load() }

// RequestRefresh asks every engine to republish its active signals.
// Requests coalesce while one is pending.
func (h *Host) RequestRefresh() {
	select {
	case h.refresh <- struct{}{}:
	default:
	}
}

// Run processes inputs until ctx ends.
func (h *Host) Run(ctx context.Context) error {
	ticker := time.NewTicker(h.cfg.Sweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case st := <-h.books:
			h.apply(st)
		case <-ticker.C:
			h.sweep()
		case <-h.refresh:
			h.refreshAll()
		}
	}
}

func (h *Host) apply(st book.State) {
	for i := range h.instances {
		in := &h.instances[i]
		if st.BaseAssetID != in.AssetID || !in.venues[st.Venue] {
			continue
		}
		muts, err := in.engine.Apply(st)
		if err != nil {
			h.logger.Error("engine rejected book state", "venue", st.Venue, "asset", st.BaseAssetID, "error", err)
			continue
		}
		h.emit(in, muts)
	}
}

func (h *Host) sweep() {
	for i := range h.instances {
		in := &h.instances[i]
		h.emit(in, in.engine.Sweep(in.Config.Clock()))
	}
}

func (h *Host) refreshAll() {
	for i := range h.instances {
		in := &h.instances[i]
		muts, err := in.engine.Refresh()
		if err != nil {
			h.logger.Error("engine refresh failed", "asset", in.AssetID, "view", in.View.Key(), "error", err)
			continue
		}
		h.emit(in, muts)
	}
}

func (h *Host) emit(in *instance, muts []engine.Mutation) {
	for _, m := range muts {
		if err := h.cfg.Sink.Publish(m, in.Partition); err != nil {
			h.logger.Error("mutation not published", "asset", in.AssetID, "error", err)
		}
	}
}
