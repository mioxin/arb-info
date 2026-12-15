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
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/history/historydb"
	"github.com/mioxin/arb-info/internal/signals"
	"github.com/mioxin/arb-info/internal/signals/fenced"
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
	// RequestRefresh, when set before the first Handle, asks the engines to
	// re-assert their epoch markers and republish their signals. It is
	// called after a committed stream gap and after dropping a mutation of
	// a higher epoch than the stored one: either can mean a lost marker,
	// which would otherwise fence the new owner's mutations indefinitely.
	RequestRefresh func()

	pool   *pgxpool.Pool
	fenced *fenced.Consumer
	rule   Materiality
	logger *slog.Logger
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
	w := &Writer{pool: pool, rule: rule, logger: logger}
	var err error
	w.fenced, err = fenced.New("history", pool, func(tx pgx.Tx) (fenced.Store, fenced.Callbacks) {
		s := &txStore{w: w, q: historydb.New(tx), consumer: consumer}
		return s, s
	}, logger)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// Handle is the signals.Handler of the history consumer. One transaction
// covers the stream position, the partition's epoch fence, the episode
// summary and the stored event (fenced.Consumer.Tx).
func (w *Writer) Handle(ctx context.Context, ev signals.Event, d signals.Delivery) error {
	refresh, err := w.fenced.Tx(ctx, ev, d)
	if refresh && w.RequestRefresh != nil {
		w.RequestRefresh()
	}
	return err
}

// txStore is the history consumer's fence bookkeeping and effects inside
// one transaction. Reapplying events after a recreated stream is safe:
// the episode summary only moves forward and events are unique per
// (episode, revision).
type txStore struct {
	w        *Writer
	q        *historydb.Queries
	consumer string
}

var (
	_ fenced.Store     = (*txStore)(nil)
	_ fenced.Callbacks = (*txStore)(nil)
)

func (s *txStore) LockOffset(ctx context.Context) (int64, bool, error) {
	seq, err := s.q.ConsumerOffset(ctx, s.consumer)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return seq, err == nil, err
}

func (s *txStore) SaveOffset(ctx context.Context, seq int64) error {
	return s.q.SaveConsumerOffset(ctx, historydb.SaveConsumerOffsetParams{Consumer: s.consumer, StreamSeq: seq})
}

func (s *txStore) RecordGap(ctx context.Context, from, to, lost int64) error {
	return s.q.InsertStreamGap(ctx, historydb.InsertStreamGapParams{
		FromSeq: pgInt8(from), ToSeq: pgInt8(to), LostCount: lost,
	})
}

// StoredEpoch reads a missing row as epoch 0, like a row that only counts
// fenced mutations.
func (s *txStore) StoredEpoch(ctx context.Context, partition string) (int64, error) {
	epoch, err := s.q.PartitionEpoch(ctx, partition)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return epoch, err
}

func (s *txStore) RaiseEpoch(ctx context.Context, partition string, epoch int64) error {
	return s.q.RaisePartitionEpoch(ctx, historydb.RaisePartitionEpochParams{Partition: partition, Epoch: epoch})
}

func (s *txStore) RecordFenced(ctx context.Context, partition string, seq int64) error {
	return s.q.RecordFenced(ctx, historydb.RecordFencedParams{Partition: partition, LastFencedSeq: pgInt8(seq)})
}

func (s *txStore) Apply(ctx context.Context, m fenced.Message) error {
	return s.w.apply(ctx, s.q, m.Event, m.Delivery, m.Partition, m.Epoch)
}

// CloseOlder withdraws every open, unexpired episode of the partition
// opened under an older epoch than the marker's, at the marker's time and
// the episode's next revision. Each withdrawal is stored as an event of
// the marker's stream sequence, matching the Redis log entry the
// projection writes for it.
func (s *txStore) CloseOlder(ctx context.Context, msg fenced.Message) error {
	m, partition, seq := *msg.Event.Marker, msg.Partition, int64(msg.Delivery.StreamSeq)
	open, err := s.q.OpenEpisodesBeforeEpoch(ctx, historydb.OpenEpisodesBeforeEpochParams{Partition: partition, AtMs: m.AtMS, Epoch: msg.Epoch})
	if err != nil {
		return err
	}
	for _, ep := range open {
		rev := ep.LastRevision + 1
		if err := s.q.AdvanceEpisode(ctx, historydb.AdvanceEpisodeParams{
			EpisodeID: ep.EpisodeID, LastRevision: rev, ExpiresAtMs: ep.ExpiresAtMs,
			WithdrawnAtMs: pgInt8(m.AtMS), WithdrawReason: pgText(engine.ReasonMarketUnavailable),
		}); err != nil {
			return err
		}
		if err := s.q.InsertEvent(ctx, historydb.InsertEventParams{
			EpisodeID: ep.EpisodeID, Revision: rev, EventType: signals.TypeWithdraw, Epoch: m.Epoch,
			Partition: partition, StreamSeq: seq, EventTimeMs: m.AtMS,
			Payload: signals.CloseWithdrawal(ep.EpisodeID, rev, m.AtMS, ep.ExpiresAtMs, m.Epoch),
		}); err != nil {
			return err
		}
	}
	if len(open) > 0 {
		s.w.logger.Info("history epoch raised; older episodes closed", "partition", partition, "epoch", m.Epoch, "closed", len(open))
	}
	return nil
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

// apply advances the episode of a mutation admitted under ownerEpoch, and
// stores the event when it is the first one of the episode or material.
func (w *Writer) apply(ctx context.Context, q *historydb.Queries, ev signals.Event, d signals.Delivery, partition string, ownerEpoch int64) error {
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
			OwnerEpoch: pgInt8(ownerEpoch),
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

func pgText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
func pgInt8(v int64) pgtype.Int8  { return pgtype.Int8{Int64: v, Valid: true} }
