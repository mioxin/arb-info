package signals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Delivery describes one consumed message.
type Delivery struct {
	Subject   string
	StreamSeq uint64
	Delivered uint64
}

// Partition is the partition token of the delivery's lifecycle subject
// (<type>.<partition>), the one every consumer fences and closes by.
func (d Delivery) Partition() (string, error) {
	for _, t := range []string{TypeUpsert, TypeWithdraw, TypeEpoch} {
		if p, ok := strings.CutPrefix(d.Subject, t+"."); ok && p != "" && !strings.Contains(p, ".") {
			return p, nil
		}
	}
	return "", fmt.Errorf("signals: subject %q is not a lifecycle subject", d.Subject)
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
	// AckWait is the consumer's ack deadline. Each handler attempt is
	// bounded by AckWait/3, so a stuck store cannot hold the single
	// in-flight message past its deadline, and a consumer host that lost
	// its role stops within that bound.
	AckWait time.Duration
	// Connected reports whether the connection the consumer uses is up.
	Connected func() bool
	Logger    *slog.Logger
}

// drainTimeout bounds the wait for messages in flight when ctx ends, which
// a lost connection would otherwise hold up.
const drainTimeout = 2 * time.Second

// pullRecheck is how long a message may take before the pull request
// behind it is checked.
const pullRecheck = 100 * time.Millisecond

// Consume handles messages strictly in delivery order until ctx ends; one
// delivered but not handled by then is handed back for redelivery. A
// transient handler error is retried in place, extending the ack deadline,
// so later messages never overtake a failing one; an undecodable message or
// a permanent error is terminated and logged.
func Consume(ctx context.Context, cons jetstream.Consumer, cfg ConsumeConfig, handle Handler) error {
	if cfg.Prefetch <= 0 || cfg.RetryMin <= 0 || cfg.RetryMax < cfg.RetryMin || cfg.AckWait/3 <= 0 || cfg.Connected == nil {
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
	// When ctx ends the iterator drains: Stop would discard a message the
	// server has already delivered, and with one message in flight the next
	// consumer holder would wait the whole AckWait for it.
	draining, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	stop := context.AfterFunc(ctx, func() {
		it.Drain()
		time.AfterFunc(drainTimeout, giveUp)
	})
	defer stop()
	defer it.Stop()
	handBack := func(msg jetstream.Msg, d Delivery) {
		if err := msg.Nak(); err != nil {
			logger.Warn("event nak failed", "subject", d.Subject, "stream_seq", d.StreamSeq, "error", err)
		}
	}
	// nats.go 1.56 skips the next pull request while its last one is still
	// being marked as sent. With one message per request nothing then asks
	// for more until the missing heartbeat ends the consumer after 30 s. A
	// second Next sends the skipped request if the mark was cleared within
	// 100 ms (pullRecheck). It has no time limit, so that a silent server is
	// still noticed by its heartbeat.
	//
	// Each Next has its own heartbeat timer, and only the call that receives
	// the disconnect event stops it. While the connection is down the calls
	// therefore stay short: an unlimited one that missed the event would end
	// the consumer after 30 s of outage.
	next := func() (jetstream.Msg, error) {
		for {
			msg, err := it.Next(jetstream.NextMaxWait(pullRecheck))
			switch {
			case !errors.Is(err, nats.ErrTimeout):
				return msg, err
			case cfg.Connected():
				return it.Next(jetstream.NextContext(draining))
			case draining.Err() != nil:
				return nil, draining.Err()
			}
		}
	}
	for {
		msg, err := next()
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
		if ctx.Err() != nil {
			handBack(msg, d)
			continue
		}
		ev, err := Decode(msg.Data())
		if err != nil {
			terminate(msg, logger, d, err)
			continue
		}
		if err := handleWithRetry(ctx, msg, cfg, logger, d, func(actx context.Context) error { return handle(actx, ev, d) }); err != nil {
			switch {
			case errors.Is(err, ErrAbandon):
				return err
			case errors.Is(err, ErrPermanent):
				terminate(msg, logger, d, err)
				continue
			default: // ctx ended: hand the message back for immediate redelivery
				handBack(msg, d)
				continue
			}
		}
		// Wait for the server to confirm: with one message in flight a lost
		// ack would stall the consumer for the whole AckWait. On failure the
		// effect is still committed and the redelivery is deduplicated. The
		// ack also goes out when ctx just ended: the effect is committed, and
		// a next consumer holder should not wait AckWait for a redelivery.
		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		if err := msg.DoubleAck(ackCtx); err != nil {
			logger.Warn("event ack failed", "subject", d.Subject, "stream_seq", d.StreamSeq, "error", err)
		}
		cancel()
	}
}

// handleWithRetry runs attempts until one succeeds or fails for good. Each
// attempt gets its own AckWait/3 deadline. The deadline only bounds the
// client side: a Redis Lua script already running is not aborted by it and
// may still commit, which is safe because the retry of the same message is
// deduplicated by its stream sequence (seq == last); on PostgreSQL a
// cancelled context rolls the transaction back, so the retry starts clean.
func handleWithRetry(ctx context.Context, msg jetstream.Msg, cfg ConsumeConfig, logger *slog.Logger, d Delivery, attempt func(context.Context) error) error {
	wait := cfg.RetryMin
	for {
		actx, cancel := context.WithTimeout(ctx, cfg.AckWait/3)
		err := attempt(actx)
		cancel()
		if err == nil || errors.Is(err, ErrPermanent) || errors.Is(err, ErrAbandon) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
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
