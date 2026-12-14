package projection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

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
	return &Writer{store: store, refresh: refresh, logger: logger}, nil
}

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

// Handle is the signals.Handler of the projection consumer.
func (w *Writer) Handle(ctx context.Context, ev signals.Event, d signals.Delivery) error {
	m, err := Prepare(ev, d.StreamSeq)
	if err != nil {
		return fmt.Errorf("%w: %v", signals.ErrPermanent, err)
	}
	res, err := w.store.Apply(ctx, m)
	if errors.Is(err, ErrNoEpoch) {
		// Redis restarted and came back empty: start a new epoch, rebuild
		// from the engines, and apply this event to the new epoch.
		if err := w.ensureEpoch(ctx); err != nil {
			return err
		}
		res, err = w.store.Apply(ctx, m)
	}
	if err != nil {
		return err
	}
	if res.StreamGap {
		w.logger.Warn("projection stream gap; requesting engine refresh", "stream_seq", d.StreamSeq)
		w.refresh()
	}
	return nil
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
