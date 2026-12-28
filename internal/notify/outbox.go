package notify

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
)

// Outbox timings and retention (docs/contracts/v1/README.md, "Notifier").
const (
	outboxTick        = 250 * time.Millisecond
	sweepBatch        = 1000
	retentionEvery    = time.Hour
	retentionBatch    = 1000
	deliveryRetain    = 30 * 24 * time.Hour
	closedStateRetain = 24 * time.Hour
	gapRetain         = 30 * 24 * time.Hour
	// removedMemberRetain keeps removed memberships for the admin's view.
	removedMemberRetain = 7 * 24 * time.Hour
)

// outbox is the leader's delivery loop: it wakes on the consumer's signal
// after a commit, or every outboxTick, and classifies due deliveries that
// can no longer be sent (superseded, revoked, suppressed, expired), so
// deliveries end honestly even while nothing sends them. Hourly it prunes
// what outlived its retention.
type outbox struct {
	q       *notifydb.Queries
	lease   *Lease
	wake    <-chan struct{}
	clock   clock
	metrics *deliveryMetrics
	logger  *slog.Logger
}

func (o *outbox) run(ctx context.Context) error {
	t := time.NewTicker(outboxTick)
	defer t.Stop()
	prune := time.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-o.wake:
		case <-t.C:
		}
		if err := o.lease.Wait(ctx); err != nil {
			return nil
		}
		if err := o.sweep(ctx); err != nil && ctx.Err() == nil {
			o.logger.Warn("delivery sweep failed", "error", err)
		}
		if time.Now().After(prune) {
			if err := o.prune(ctx); err != nil && ctx.Err() == nil {
				o.logger.Warn("notify retention failed", "error", err)
			}
			prune = time.Now().Add(retentionEvery)
		}
	}
}

// sweep declares abandoned sends unknown and classifies one batch of due
// deliveries.
func (o *outbox) sweep(ctx context.Context) error {
	now := o.clock.Now()
	stale, err := o.q.SweepStaleSends(ctx, timestamptz(now.Add(-staleSendAfter)))
	if err != nil {
		return err
	}
	if stale > 0 {
		o.metrics.count("unknown", stale)
		o.logger.Warn("abandoned sends declared unknown", "unknown", stale)
	}
	rows, err := o.q.SweepDue(ctx, notifydb.SweepDueParams{
		Now: timestamptz(now), NowMs: now.UnixMilli(), MaxAttempts: maxAttempts, Batch: sweepBatch,
	})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	counts := map[string]int64{}
	for _, r := range rows {
		counts[r.State]++
	}
	attrs := make([]any, 0, 2*len(counts))
	for state, n := range counts {
		o.metrics.count(state, n)
		attrs = append(attrs, state, n)
	}
	o.logger.Info("deliveries closed by the sweep", attrs...)
	return nil
}

// prune deletes deliveries and stream gaps older than 30 days, closed
// rule state older than 24 hours and removed memberships older than 7
// days, a batch at a time so each statement
// stays under the role's statement timeout.
func (o *outbox) prune(ctx context.Context) error {
	now := o.clock.Now()
	at := func(d time.Duration) pgtype.Timestamptz { return pgtype.Timestamptz{Time: now.Add(-d), Valid: true} }
	pruners := map[string]func() (int64, error){
		"deliveries": func() (int64, error) {
			return o.q.DeleteDeliveriesBefore(ctx, notifydb.DeleteDeliveriesBeforeParams{Cutoff: at(deliveryRetain), Batch: retentionBatch})
		},
		"rule state": func() (int64, error) {
			return o.q.DeleteClosedStatesBefore(ctx, notifydb.DeleteClosedStatesBeforeParams{Cutoff: at(closedStateRetain), Batch: retentionBatch})
		},
		"stream gaps": func() (int64, error) {
			return o.q.DeleteStreamGapsBefore(ctx, notifydb.DeleteStreamGapsBeforeParams{Cutoff: at(gapRetain), Batch: retentionBatch})
		},
		"removed memberships": func() (int64, error) {
			return o.q.DeleteRemovedMembershipsBefore(ctx, notifydb.DeleteRemovedMembershipsBeforeParams{Cutoff: at(removedMemberRetain), Batch: retentionBatch})
		},
	}
	for name, del := range pruners {
		for {
			n, err := del()
			if err != nil {
				return fmt.Errorf("prune %s: %w", name, err)
			}
			if n < retentionBatch {
				break
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}
