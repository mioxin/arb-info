package projection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/metrics"
	"github.com/mioxin/arb-info/internal/signals"
)

// Writer is the projection consumer: it applies lifecycle events to the
// Redis store and asks the engines for a refresh whenever the store cannot
// be rebuilt from the stream, that is after the store lost its state or
// the stream skipped messages.
type Writer struct {
	store   *Redis
	refresh func()
	logger  *slog.Logger

	epochFenced  atomic.Int64
	raiseRetries atomic.Int64
	delay        prometheus.Histogram
}

// WriterStats counts the writer's epoch-fence activity since it started.
type WriterStats struct {
	// EpochFenced counts messages the epoch fence dropped.
	EpochFenced int64
	// RaiseRetries counts marker raises re-read because the maintenance
	// prune changed a candidate in between.
	RaiseRetries int64
}

// Stats returns the counters for the runtime report.
func (w *Writer) Stats() WriterStats {
	return WriterStats{EpochFenced: w.epochFenced.Load(), RaiseRetries: w.raiseRetries.Load()}
}

// NewWriter binds the store and the refresh callback. It does not touch
// Redis: Start does, so publication and history run while Redis is down.
func NewWriter(store *Redis, refresh func(), logger *slog.Logger) (*Writer, error) {
	if store == nil || refresh == nil {
		return nil, errors.New("projection: writer needs a store and a refresh callback")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Writer{store: store, refresh: refresh, logger: logger, delay: prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "arb_signal_projection_delay_seconds",
		Help: "Time from the calculation of a signal until readers can see it in Redis.",
		// Signals wait here while Redis is away, so the delay can reach minutes.
		Buckets: slices.Concat(prometheus.DefBuckets, []float64{30, 60, 300}),
	})}, nil
}

// Metrics are the writer's collectors.
func (w *Writer) Metrics() []prometheus.Collector { return []prometheus.Collector{w.delay} }

// Start waits until Redis answers, checks that it is volatile and makes
// sure the store has an epoch, requesting a refresh if it created one.
// Connection errors are retried every retry until ctx ends; a persistent
// or evicting Redis is a deployment error and is returned.
func (w *Writer) Start(ctx context.Context, retry time.Duration) error {
	for {
		err := w.store.CheckVolatile(ctx)
		if err == nil {
			err = w.ensureEpoch(ctx)
		}
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrNotVolatile):
			return err
		}
		w.logger.Warn("projection store unavailable; retrying", "retry_in", retry, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}

func (w *Writer) ensureEpoch(ctx context.Context) error {
	epoch, created, err := w.store.EnsureEpoch(ctx)
	if err != nil {
		return err
	}
	if created {
		w.logger.Info("projection epoch created; requesting engine refresh", "epoch", epoch)
		w.refresh()
	}
	return nil
}

// Handle is the signals.Handler of the projection consumer. Epoch markers
// raise their partition's epoch; mutations pass the epoch fence first.
func (w *Writer) Handle(ctx context.Context, ev signals.Event, d signals.Delivery) error {
	commit, err := prepare(w.store, ev, d)
	if err != nil {
		return fmt.Errorf("%w: %v", signals.ErrPermanent, err)
	}
	res, err := commit(ctx)
	if errors.Is(err, ErrNoEpoch) {
		// Redis restarted and came back empty: start a new epoch, rebuild
		// from the engines, and apply this event to the new epoch.
		if err := w.ensureEpoch(ctx); err != nil {
			return err
		}
		res, err = commit(ctx)
	}
	if err != nil {
		return err
	}
	if res.Retries > 0 {
		w.raiseRetries.Add(int64(res.Retries))
		w.logger.Warn("projection epoch raise re-read changed candidates", "stream_seq", d.StreamSeq, "retries", res.Retries)
	}
	switch res.Outcome {
	case Applied:
		if u := ev.Upsert; u != nil {
			w.delay.Observe(metrics.Delay(u.Signal.CalculatedAtMS, time.Now().UnixMilli()))
		}
	case EpochFenced:
		w.epochFenced.Add(1)
		w.logger.Debug("projection message dropped by the epoch fence", "subject", d.Subject, "stream_seq", d.StreamSeq, "epoch", ev.Epoch)
	case Raised:
		if res.Closed > 0 {
			w.logger.Info("projection epoch raised; older episodes closed", "subject", d.Subject, "epoch", ev.Epoch, "closed", res.Closed)
		}
	}
	if res.StreamGap {
		w.logger.Warn("projection stream gap; requesting engine refresh", "stream_seq", d.StreamSeq)
		w.refresh()
	}
	return nil
}

// committer is the write side of a store: Redis in production, Memory in
// the shared behaviour test.
type committer interface {
	Apply(ctx context.Context, m Mutation) (Result, error)
	Raise(ctx context.Context, mk EpochMarker) (Result, error)
}

// prepare turns one consumed event into the store call that commits it.
// The partition comes from the subject; a marker must name the same one.
func prepare(st committer, ev signals.Event, d signals.Delivery) (func(context.Context) (Result, error), error) {
	partition, err := d.Partition()
	if err != nil {
		return nil, err
	}
	if mk := ev.Marker; mk != nil {
		if mk.Partition != partition {
			return nil, fmt.Errorf("projection: marker of partition %q on subject %q", mk.Partition, d.Subject)
		}
		em := EpochMarker{StreamSeq: d.StreamSeq, Partition: partition, Epoch: signals.ParseEpoch(mk.Epoch), AtMS: mk.AtMS}
		return func(ctx context.Context) (Result, error) { return st.Raise(ctx, em) }, nil
	}
	m, err := Prepare(ev, d.StreamSeq)
	if err != nil {
		return nil, err
	}
	m.Partition = partition
	return func(ctx context.Context) (Result, error) { return st.Apply(ctx, m) }, nil
}

// RunMaintenance runs every interval until ctx ends. It restores the epoch
// of a Redis that restarted while no event arrived, so readers recover
// without waiting for market activity, and removes expired signals.
func (w *Writer) RunMaintenance(ctx context.Context, interval time.Duration, now func() int64) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := w.ensureEpoch(ctx); err != nil && ctx.Err() == nil {
				w.logger.Warn("projection epoch check failed", "error", err)
				continue
			}
			if _, err := w.store.Prune(ctx, now(), 1000); err != nil && ctx.Err() == nil {
				w.logger.Warn("projection prune failed", "error", err)
			}
		}
	}
}
