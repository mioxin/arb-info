// Package history persists the signal lifecycle in PostgreSQL: a summary
// row per episode advanced by every revision, the material revisions with
// their full reproducible payload, and the intervals in which the history
// is known to be incomplete.
package history

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/apd/v3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/history/historydb"
	"github.com/mioxin/arb-info/internal/signals"
)

// Materiality decides which upserts are stored in full. The first event
// of an episode and every withdrawal are always stored.
type Materiality struct {
	// NetChange is the relative change of net profit, against the last
	// stored revision, that makes an upsert material.
	NetChange *apd.Decimal
	// MaxInterval stores an upsert when this much event time passed since
	// the last stored revision.
	MaxInterval time.Duration
}

// DefaultMateriality stores net-profit moves of at least 10 % and at least
// one revision every 5 seconds.
func DefaultMateriality() Materiality {
	return Materiality{NetChange: apd.New(1, -1), MaxInterval: 5 * time.Second}
}

// Writer applies lifecycle events to PostgreSQL.
type Writer struct {
	pool     *pgxpool.Pool
	consumer string
	rule     Materiality
	logger   *slog.Logger
}

// NewWriter binds a writer to the durable consumer name whose stream
// position it tracks.
func NewWriter(pool *pgxpool.Pool, consumer string, rule Materiality, logger *slog.Logger) (*Writer, error) {
	switch {
	case pool == nil || consumer == "":
		return nil, errors.New("history: pool and consumer name are required")
	case rule.NetChange == nil || rule.NetChange.Sign() <= 0 || rule.MaxInterval <= 0:
		return nil, errors.New("history: materiality thresholds must be positive")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Writer{pool: pool, consumer: consumer, rule: rule, logger: logger}, nil
}

// Handle is the signals.Handler of the history consumer. One transaction
// covers the stream position, the episode summary and the stored event, so
// a redelivered message is recognized by its stream sequence.
func (w *Writer) Handle(ctx context.Context, ev signals.Event, d signals.Delivery) error {
	partition, err := partitionOf(d.Subject)
	if err != nil {
		return fmt.Errorf("%w: %v", signals.ErrPermanent, err)
	}
	err = pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		q := historydb.New(tx)
		dup, err := w.advanceOffset(ctx, q, d.StreamSeq)
		if err != nil || dup {
			return err
		}
		return w.apply(ctx, q, ev, d, partition)
	})
	return classify(err)
}

// advanceOffset locks the consumer's stream position. Delivery is in
// stream order (MaxAckPending 1), so the current position again is a
// redelivery of the committed message, and a jump records the skipped
// range. A lower sequence means the stream was recreated: the position is
// reset and the event applied, which is safe because the episode summary
// only moves forward and events are unique per (episode, revision).
func (w *Writer) advanceOffset(ctx context.Context, q *historydb.Queries, seq uint64) (duplicate bool, err error) {
	s := int64(seq)
	last, err := q.ConsumerOffset(ctx, w.consumer)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return false, err
	case s == last:
		return true, nil
	case s < last:
		w.logger.Warn("history stream sequence went back; stream was recreated", "from_seq", last, "to_seq", s)
	case s > last+1:
		if err := q.InsertStreamGap(ctx, historydb.InsertStreamGapParams{
			FromSeq: pgtype.Int8{Int64: last + 1, Valid: true}, ToSeq: pgtype.Int8{Int64: s - 1, Valid: true}, LostCount: s - 1 - last,
		}); err != nil {
			return false, err
		}
		w.logger.Warn("history stream gap", "from_seq", last+1, "to_seq", s-1)
	}
	return false, q.SaveConsumerOffset(ctx, historydb.SaveConsumerOffsetParams{Consumer: w.consumer, StreamSeq: s})
}

// fields are the episode facts carried by one event.
type fields struct {
	preset, size, fill, net pgtype.Text
	firstSeen, lastSeen     pgtype.Int8
	expiresAt               int64
	withdrawnAt             pgtype.Int8
	reason                  pgtype.Text
	eventTime               int64
}

func eventFields(ev signals.Event) fields {
	if u := ev.Upsert; u != nil {
		s := u.Signal
		return fields{
			preset: pgText(s.PresetVersion), size: pgText(s.RequestedQuote),
			fill: pgText(s.Fill), net: pgText(s.NetProfitQuote),
			firstSeen: pgInt8(s.FirstSeenMS), lastSeen: pgInt8(s.LastSeenMS),
			expiresAt: s.ExpiresAtMS, eventTime: s.CalculatedAtMS,
		}
	}
	wd := ev.Withdrawal
	return fields{
		expiresAt: wd.ExpiresAtMS, withdrawnAt: pgInt8(wd.WithdrawnAtMS),
		reason: pgText(wd.Reason), eventTime: wd.WithdrawnAtMS,
	}
}

func (w *Writer) apply(ctx context.Context, q *historydb.Queries, ev signals.Event, d signals.Delivery, partition string) error {
	f := eventFields(ev)
	ep, err := q.EpisodeForUpdate(ctx, ev.EpisodeID)
	first := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !first {
		return err
	}
	if first {
		err = q.InsertEpisode(ctx, historydb.InsertEpisodeParams{
			EpisodeID: ev.EpisodeID, Partition: partition,
			PresetVersion: f.preset, RequestedQuote: f.size,
			FirstSeenMs: f.firstSeen, LastSeenMs: f.lastSeen,
			LastRevision: ev.Revision, ExpiresAtMs: f.expiresAt,
			WithdrawnAtMs: f.withdrawnAt, WithdrawReason: f.reason,
		})
	} else {
		err = q.AdvanceEpisode(ctx, historydb.AdvanceEpisodeParams{
			EpisodeID: ev.EpisodeID, LastRevision: ev.Revision,
			PresetVersion: f.preset, RequestedQuote: f.size,
			FirstSeenMs: f.firstSeen, LastSeenMs: f.lastSeen,
			ExpiresAtMs: f.expiresAt, WithdrawnAtMs: f.withdrawnAt, WithdrawReason: f.reason,
		})
	}
	if err != nil {
		return err
	}
	if !first && !w.material(ep, ev, f) {
		return nil
	}
	if err := q.InsertEvent(ctx, historydb.InsertEventParams{
		EpisodeID: ev.EpisodeID, Revision: ev.Revision, EventType: ev.Type, Epoch: ev.Epoch,
		Partition: partition, StreamSeq: int64(d.StreamSeq), EventTimeMs: f.eventTime, Payload: ev.Raw,
	}); err != nil {
		return err
	}
	if ev.Upsert == nil {
		return nil
	}
	return q.MarkStored(ctx, historydb.MarkStoredParams{
		EpisodeID: ev.EpisodeID, StoredRevision: pgInt8(ev.Revision),
		StoredFill: f.fill, StoredNetQuote: f.net, StoredAtMs: pgInt8(f.eventTime),
	})
}

// material reports whether an upsert after the episode's first stored
// event deserves its own row. Withdrawals always do; an older revision
// never does.
func (w *Writer) material(ep historydb.ArbSignalEpisode, ev signals.Event, f fields) bool {
	if ev.Upsert == nil {
		return true
	}
	if ep.StoredRevision.Valid && ev.Revision <= ep.StoredRevision.Int64 {
		return false
	}
	if !ep.StoredRevision.Valid || ep.StoredFill.String != f.fill.String {
		return true
	}
	if f.eventTime-ep.StoredAtMs.Int64 >= w.rule.MaxInterval.Milliseconds() {
		return true
	}
	return netMoved(ep.StoredNetQuote.String, f.net.String, w.rule.NetChange)
}

// netMoved reports a sign change, or a relative change of at least limit.
// Net profit is the signed decimal produced by the pricing core.
func netMoved(oldS, newS string, limit *apd.Decimal) bool {
	oldD, _, err1 := apd.NewFromString(oldS)
	newD, _, err2 := apd.NewFromString(newS)
	if err1 != nil || err2 != nil {
		return true
	}
	if oldD.Sign() != newD.Sign() {
		return true
	}
	if oldD.IsZero() {
		return false
	}
	ctx := apd.BaseContext.WithPrecision(34)
	var diff, rel apd.Decimal
	if _, err := ctx.Sub(&diff, newD, oldD); err != nil {
		return true
	}
	if _, err := ctx.Quo(&rel, diff.Abs(&diff), new(apd.Decimal).Abs(oldD)); err != nil {
		return true
	}
	return rel.Cmp(limit) >= 0
}

// RecordPublishLoss stores an interval of mutations the engine could not
// publish. It is the publisher's loss callback.
func (w *Writer) RecordPublishLoss(ctx context.Context, from, to, count int64) error {
	return historydb.New(w.pool).InsertPublishGap(ctx, historydb.InsertPublishGapParams{
		FromMs: pgInt8(from), ToMs: pgInt8(to), LostCount: count,
	})
}

// Prune deletes history older than cutoff, batch rows per statement at a
// time until every table is clean, and returns the number of deleted rows.
func (w *Writer) Prune(ctx context.Context, cutoff time.Time, batch int32) (int64, error) {
	q := historydb.New(w.pool)
	at := pgtype.Timestamptz{Time: cutoff, Valid: true}
	var total int64
	for _, del := range []func() (int64, error){
		func() (int64, error) {
			return q.DeleteEventsBefore(ctx, historydb.DeleteEventsBeforeParams{Cutoff: at, Batch: batch})
		},
		func() (int64, error) {
			return q.DeleteEpisodesBefore(ctx, historydb.DeleteEpisodesBeforeParams{Cutoff: at, Batch: batch})
		},
		func() (int64, error) {
			return q.DeleteGapsBefore(ctx, historydb.DeleteGapsBeforeParams{Cutoff: at, Batch: batch})
		},
	} {
		for {
			n, err := del()
			if err != nil {
				return total, fmt.Errorf("history: prune: %w", err)
			}
			total += n
			if n < int64(batch) {
				break
			}
			if err := ctx.Err(); err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

// classify turns database errors no retry can fix into permanent ones.
func classify(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code[:2] == "22" || pgErr.Code[:2] == "23") {
		return fmt.Errorf("%w: %v", signals.ErrPermanent, err)
	}
	return err
}

func partitionOf(subject string) (string, error) {
	for _, prefix := range []string{signals.TypeUpsert + ".", signals.TypeWithdraw + "."} {
		if len(subject) > len(prefix) && subject[:len(prefix)] == prefix {
			return subject[len(prefix):], nil
		}
	}
	return "", fmt.Errorf("history: subject %q is not a lifecycle subject", subject)
}

func pgText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
func pgInt8(v int64) pgtype.Int8  { return pgtype.Int8{Int64: v, Valid: true} }
