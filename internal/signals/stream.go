package signals

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// StreamName is the JetStream stream that retains lifecycle mutations.
const StreamName = "SIGNALS"

// StreamConfig bounds the SIGNALS stream. The defaults suit the synthetic
// demo; stage 11 re-measures them against the admitted load.
type StreamConfig struct {
	MaxAge          time.Duration
	MaxBytes        int64
	DuplicateWindow time.Duration
}

// DefaultStreamConfig returns the demo limits: one hour or 1 GiB,
// whichever is reached first, and a two-minute deduplication window.
func DefaultStreamConfig() StreamConfig {
	return StreamConfig{MaxAge: time.Hour, MaxBytes: 1 << 30, DuplicateWindow: 2 * time.Minute}
}

func (c StreamConfig) validate() error {
	switch {
	case c.MaxAge <= 0:
		return errors.New("signals: stream max age must be positive")
	case c.MaxBytes <= 0:
		return errors.New("signals: stream max bytes must be positive")
	case c.DuplicateWindow <= 0 || c.DuplicateWindow > c.MaxAge:
		return errors.New("signals: duplicate window must be positive and within the max age")
	}
	return nil
}

// EnsureStream creates or updates the SIGNALS stream with bounded age and
// size. Old messages are discarded first, so publishers are never refused
// for space.
func EnsureStream(ctx context.Context, js jetstream.JetStream, c StreamConfig) (jetstream.Stream, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	s, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       StreamName,
		Subjects:   []string{TypeUpsert + ".*", TypeWithdraw + ".*", TypeEpoch + ".*"},
		Retention:  jetstream.LimitsPolicy,
		Storage:    jetstream.FileStorage,
		Discard:    jetstream.DiscardOld,
		MaxAge:     c.MaxAge,
		MaxBytes:   c.MaxBytes,
		Duplicates: c.DuplicateWindow,
		Replicas:   1,
	})
	if err != nil {
		return nil, fmt.Errorf("signals: ensure stream %s: %w", StreamName, err)
	}
	return s, nil
}

// ConsumerConfig is a durable, explicitly acknowledged pull consumer of
// every lifecycle subject, epoch markers included: the handlers' stream-
// sequence checks need every message of the stream. MaxAckPending is 1: with more in flight,
// JetStream redelivers an unacknowledged message after newer ones, and the
// handlers' stream-sequence checks would read the newer message as a gap
// and the redelivery as a duplicate. One pending message keeps delivery in
// stream order, redeliveries included.
func ConsumerConfig(durable string, ackWait time.Duration) jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:        durable,
		AckPolicy:      jetstream.AckExplicitPolicy,
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		AckWait:        ackWait,
		MaxAckPending:  1,
		MaxDeliver:     -1,
		FilterSubjects: []string{TypeUpsert + ".*", TypeWithdraw + ".*", TypeEpoch + ".*"},
	}
}

// ResetConsumer returns ConsumeConfig.Reset for a durable of the stream: it
// goes back to the first unacknowledged message.
func ResetConsumer(js jetstream.JetStream, durable string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := js.ResetConsumer(ctx, StreamName, durable)
		return err
	}
}
