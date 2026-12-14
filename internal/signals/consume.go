package signals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Delivery describes one consumed message.
type Delivery struct {
	Subject   string
	StreamSeq uint64
	Delivered uint64
}

// Handler applies one event. It returns nil after committing the event's
// effect; the message is then acknowledged.
type Handler func(ctx context.Context, ev Event, d Delivery) error

// ErrPermanent marks a handler error that no retry can fix, such as a
// constraint violation. The message is terminated instead of redelivered.
var ErrPermanent = errors.New("permanent event failure")

// ErrAbandon stops consumption without acknowledging the current message,
// as a crashed process would. Tests use it to exercise redelivery.
var ErrAbandon = errors.New("consumer abandoned the message")

// ConsumeConfig bounds a consumer loop.
type ConsumeConfig struct {
	// Prefetch caps the messages buffered ahead of the handler.
	Prefetch int
	// RetryMin and RetryMax bound the backoff between attempts of a message
	// that failed with a transient error.
	RetryMin, RetryMax time.Duration
	Logger             *slog.Logger
}

// Consume handles messages strictly in delivery order until ctx ends. A
// transient handler error is retried in place, extending the ack deadline,
// so later messages never overtake a failing one; an undecodable message or
// a permanent error is terminated and logged.
func Consume(ctx context.Context, cons jetstream.Consumer, cfg ConsumeConfig, handle Handler) error {
	if cfg.Prefetch <= 0 || cfg.RetryMin <= 0 || cfg.RetryMax < cfg.RetryMin {
		return errors.New("signals: invalid consume configuration")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	it, err := cons.Messages(jetstream.PullMaxMessages(cfg.Prefetch))
	if err != nil {
		return fmt.Errorf("signals: open consumer: %w", err)
	}
	stop := context.AfterFunc(ctx, it.Stop)
	defer stop()
	defer it.Stop()
	for {
		msg, err := it.Next()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				return nil
			}
			return fmt.Errorf("signals: next message: %w", err)
		}
		meta, err := msg.Metadata()
		if err != nil {
			return fmt.Errorf("signals: message metadata: %w", err)
		}
		d := Delivery{Subject: msg.Subject(), StreamSeq: meta.Sequence.Stream, Delivered: meta.NumDelivered}
		ev, err := Decode(msg.Data())
		if err != nil {
			terminate(msg, logger, d, err)
			continue
		}
		if err := handleWithRetry(ctx, msg, cfg, logger, d, func() error { return handle(ctx, ev, d) }); err != nil {
			switch {
			case errors.Is(err, ErrAbandon):
				return err
			case errors.Is(err, ErrPermanent):
				terminate(msg, logger, d, err)
				continue
			default: // ctx ended while retrying: leave the message for redelivery
				return nil
			}
		}
		// Wait for the server to confirm: with one message in flight a lost
		// ack would stall the consumer for the whole AckWait. On failure the
		// effect is still committed and the redelivery is deduplicated.
		ackCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := msg.DoubleAck(ackCtx); err != nil {
			logger.Warn("event ack failed", "subject", d.Subject, "stream_seq", d.StreamSeq, "error", err)
		}
		cancel()
	}
}

func handleWithRetry(ctx context.Context, msg jetstream.Msg, cfg ConsumeConfig, logger *slog.Logger, d Delivery, attempt func() error) error {
	wait := cfg.RetryMin
	for {
		err := attempt()
		if err == nil || errors.Is(err, ErrPermanent) || errors.Is(err, ErrAbandon) {
			return err
		}
		logger.Warn("event handling failed; retrying", "subject", d.Subject, "stream_seq", d.StreamSeq, "retry_in", wait, "error", err)
		if perr := msg.InProgress(); perr != nil {
			logger.Warn("ack deadline extension failed", "stream_seq", d.StreamSeq, "error", perr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, cfg.RetryMax)
	}
}

func terminate(msg jetstream.Msg, logger *slog.Logger, d Delivery, cause error) {
	logger.Error("event terminated", "subject", d.Subject, "stream_seq", d.StreamSeq, "error", cause)
	if err := msg.Term(); err != nil {
		logger.Warn("event term failed", "stream_seq", d.StreamSeq, "error", err)
	}
}
