// Package fenced runs one lifecycle message through the fenced-offset
// transaction every PostgreSQL-backed lifecycle consumer shares: the
// consumer's stream position locked and advanced, redeliveries, stream
// gaps and recreated streams recognized, and the partition's epoch fence
// (signals.FenceEpoch) applied, all in the transaction that applies the
// message's effect.
package fenced

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mioxin/arb-info/internal/signals"
)

// Message is one lifecycle message admitted to the transaction.
type Message struct {
	Event    signals.Event
	Delivery signals.Delivery
	// Partition is the partition token of the delivery's subject.
	Partition string
	// Epoch is the ownership epoch of the event (signals.ParseEpoch).
	Epoch int64
}

// Store is a consumer's fence bookkeeping, bound to one transaction and
// one durable consumer.
type Store interface {
	// LockOffset locks the consumer's stream position for update; ok is
	// false when the consumer has none yet.
	LockOffset(ctx context.Context) (seq int64, ok bool, err error)
	// SaveOffset stores the consumer's stream position.
	SaveOffset(ctx context.Context, seq int64) error
	// RecordGap stores the skipped stream range from..to.
	RecordGap(ctx context.Context, from, to, lost int64) error
	// StoredEpoch is the epoch the partition is fenced to, 0 for none.
	StoredEpoch(ctx context.Context, partition string) (int64, error)
	// RaiseEpoch stores a marker's epoch, never lowering the stored one.
	RaiseEpoch(ctx context.Context, partition string, epoch int64) error
	// RecordFenced counts a dropped message of the partition.
	RecordFenced(ctx context.Context, partition string, seq int64) error
}

// Callbacks are the consumer's effects of an admitted message, run in the
// same transaction as the Store. They must be idempotent under a replay:
// a recreated stream applies its events again.
type Callbacks interface {
	// Apply applies a mutation of the stored epoch.
	Apply(ctx context.Context, m Message) error
	// CloseOlder closes the partition's episodes of an older epoch after
	// the marker m raised the stored epoch to m.Epoch.
	CloseOlder(ctx context.Context, m Message) error
}

// StoreFactory binds a Store and Callbacks to the transaction Tx opens.
type StoreFactory func(pgx.Tx) (Store, Callbacks)

// Beginner opens a transaction; *pgxpool.Pool is one.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Consumer runs messages of one fenced lifecycle consumer.
type Consumer struct {
	name     string
	db       Beginner
	newStore StoreFactory
	logger   *slog.Logger
}

// New builds a consumer. Name prefixes its log messages and errors.
func New(name string, db Beginner, newStore StoreFactory, logger *slog.Logger) (*Consumer, error) {
	if name == "" || db == nil || newStore == nil {
		return nil, errors.New("fenced: name, database and store factory are required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Consumer{name: name, db: db, newStore: newStore, logger: logger}, nil
}

// Tx applies one message in one transaction. The stream position
// advances for fenced messages too, so a redelivered message is
// recognized by its stream sequence. Refresh reports a committed stream
// gap or a dropped mutation of a higher epoch than the stored one: either
// can mean a lost marker, which the caller answers with an
// engine.refresh.v1 request. Errors no retry can fix wrap
// signals.ErrPermanent.
func (c *Consumer) Tx(ctx context.Context, ev signals.Event, d signals.Delivery) (refresh bool, err error) {
	partition, err := d.Partition()
	if err == nil && ev.Marker != nil && ev.Marker.Partition != partition {
		err = fmt.Errorf("%s: marker of partition %q on subject %q", c.name, ev.Marker.Partition, d.Subject)
	}
	if err != nil {
		return false, fmt.Errorf("%w: %v", signals.ErrPermanent, err)
	}
	m := Message{Event: ev, Delivery: d, Partition: partition, Epoch: signals.ParseEpoch(ev.Epoch)}
	err = pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		store, cb := c.newStore(tx)
		dup, gap, err := c.advanceOffset(ctx, store, int64(d.StreamSeq))
		if err != nil || dup {
			return err
		}
		higher, err := c.fence(ctx, store, cb, m)
		refresh = gap || higher
		return err
	})
	if err != nil {
		return false, classify(err)
	}
	return refresh, nil
}

// advanceOffset locks the consumer's stream position. Delivery is in
// stream order (MaxAckPending 1), so the current position again is a
// redelivery of the committed message, and a jump records the skipped
// range. A lower sequence means the stream was recreated: the position is
// reset and the event applied again. Callbacks must therefore be
// idempotent under such a replay (for example, effects that only move
// forward and are unique per episode revision).
func (c *Consumer) advanceOffset(ctx context.Context, s Store, seq int64) (duplicate, gap bool, err error) {
	last, ok, err := s.LockOffset(ctx)
	switch {
	case err != nil:
		return false, false, err
	case !ok:
	case seq == last:
		return true, false, nil
	case seq < last:
		c.logger.Warn(c.name+" stream sequence went back; stream was recreated", "from_seq", last, "to_seq", seq)
	case seq > last+1:
		if err := s.RecordGap(ctx, last+1, seq-1, seq-1-last); err != nil {
			return false, false, err
		}
		c.logger.Warn(c.name+" stream gap; requesting engine refresh", "from_seq", last+1, "to_seq", seq-1)
		gap = true
	}
	return false, gap, s.SaveOffset(ctx, seq)
}

// fence applies the epoch rule (signals.FenceEpoch) to one message: a
// mutation of the stored epoch is applied, a marker at or above it raises
// it and closes the older episodes, and everything else is dropped and
// counted. It reports a dropped mutation of a higher epoch than the stored
// one, the sign of a lost marker.
func (c *Consumer) fence(ctx context.Context, s Store, cb Callbacks, m Message) (higher bool, err error) {
	stored, err := s.StoredEpoch(ctx, m.Partition)
	if err != nil {
		return false, err
	}
	isMarker := m.Event.Marker != nil
	switch signals.FenceEpoch(stored, stored > 0, m.Epoch, isMarker) {
	case signals.FenceApply:
		return false, cb.Apply(ctx, m)
	case signals.FenceRaise:
		if err := s.RaiseEpoch(ctx, m.Partition, m.Epoch); err != nil {
			return false, err
		}
		return false, cb.CloseOlder(ctx, m)
	}
	higher = !isMarker && m.Epoch > stored
	if higher {
		c.logger.Warn(c.name+" dropped a mutation above the stored epoch; requesting engine refresh",
			"partition", m.Partition, "stored_epoch", stored, "epoch", m.Event.Epoch, "stream_seq", m.Delivery.StreamSeq)
	}
	return higher, s.RecordFenced(ctx, m.Partition, int64(m.Delivery.StreamSeq))
}

// classify turns database errors no retry can fix (data exceptions and
// integrity violations) into permanent ones.
func classify(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		return fmt.Errorf("%w: %v", signals.ErrPermanent, err)
	}
	return err
}
