package signals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/engine"
)

// PublisherConfig bounds the publisher. QueueSize limits mutations waiting
// to be sent; the JetStream context's async max-pending option limits
// mutations sent but not yet acknowledged; StallWait limits how long one
// send waits for that window. OnLoss, when set, receives every closed
// interval of lost mutations so history can record the gap.
type PublisherConfig struct {
	QueueSize int
	StallWait time.Duration
	Clock     func() int64
	OnLoss    func(LossInterval)
	Logger    *slog.Logger
}

// LossInterval is a period during which mutations were dropped or not
// acknowledged. Consumers never see them; history records the interval.
type LossInterval struct {
	FromMS int64
	ToMS   int64
	Count  int64
}

// PublisherStats counts outcomes since start.
type PublisherStats struct {
	Enqueued  uint64
	Acked     uint64
	Duplicate uint64
	Dropped   uint64
	Failed    uint64
}

// String formats the counters for logs and evidence.
func (s PublisherStats) String() string {
	return fmt.Sprintf("enqueued=%d acked=%d duplicate=%d dropped=%d failed=%d",
		s.Enqueued, s.Acked, s.Duplicate, s.Dropped, s.Failed)
}

type outbound struct {
	msg *nats.Msg
	key string
}

type ackWait struct {
	future jetstream.PubAckFuture
	key    string
}

// Publisher sends engine mutations to JetStream without ever blocking the
// caller, and checks every acknowledgment.
type Publisher struct {
	js     jetstream.JetStream
	cfg    PublisherConfig
	logger *slog.Logger

	queueMu sync.Mutex
	queue   chan outbound
	acks    chan ackWait

	enqueued, acked, duplicate, dropped, failed atomic.Uint64

	lossMu sync.Mutex
	loss   *LossInterval
	// closed is set when Run returns; OnLoss is not called afterwards.
	closed atomic.Bool
}

// NewPublisher validates the configuration. Run must be started before
// mutations are delivered.
func NewPublisher(js jetstream.JetStream, cfg PublisherConfig) (*Publisher, error) {
	switch {
	case js == nil:
		return nil, errors.New("signals: publisher needs a JetStream context")
	case cfg.QueueSize <= 0 || cfg.StallWait <= 0:
		return nil, errors.New("signals: publisher queue size and stall wait must be positive")
	case cfg.Clock == nil:
		return nil, errors.New("signals: publisher needs a clock")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Publisher{
		js:     js,
		cfg:    cfg,
		logger: logger,
		queue:  make(chan outbound, cfg.QueueSize),
		acks:   make(chan ackWait, cfg.QueueSize),
	}, nil
}

// Publish enqueues one mutation for the partition. When the queue is full
// the oldest queued mutation is dropped, so the freshest state is sent
// first once the broker catches up.
func (p *Publisher) Publish(m engine.Mutation, partition string) error {
	data, eventType, episodeID, revision, err := Encode(m)
	if err != nil {
		return err
	}
	key := MsgID(episodeID, revision)
	msg := &nats.Msg{Subject: Subject(eventType, partition), Data: data, Header: nats.Header{}}
	msg.Header.Set(jetstream.MsgIDHeader, key)
	out := outbound{msg: msg, key: key}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	for {
		select {
		case p.queue <- out:
			p.enqueued.Add(1)
			return nil
		default:
		}
		select {
		case old := <-p.queue:
			p.dropped.Add(1)
			p.lost(old.key, errors.New("publish queue full"))
		default:
		}
	}
}

// Run sends queued mutations until ctx ends. It then sends what is still
// queued, waits up to drain for the outstanding acknowledgments, and
// reports any open loss interval through OnLoss before it returns; OnLoss
// is never called after Run returns.
func (p *Publisher) Run(ctx context.Context, drain time.Duration) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for w := range p.acks {
			p.await(w)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			p.drainQueue()
			close(p.acks)
			select {
			case <-done:
			case <-time.After(drain):
				// The ack goroutine stops with the connection; its late
				// results no longer reach OnLoss.
				p.logger.Warn("publisher stopped with unconfirmed acknowledgments", "stats", p.Stats().String())
			}
			// Close first so a late acknowledgment cannot report after Run.
			p.closed.Store(true)
			p.reportLoss()
			return nil
		case out := <-p.queue:
			p.send(out)
		}
	}
}

// drainQueue sends the mutations still queued at shutdown.
func (p *Publisher) drainQueue() {
	for {
		select {
		case out := <-p.queue:
			p.send(out)
		default:
			return
		}
	}
}

func (p *Publisher) send(out outbound) {
	future, err := p.js.PublishMsgAsync(out.msg, jetstream.WithStallWait(p.cfg.StallWait))
	if err != nil {
		p.failed.Add(1)
		p.lost(out.key, err)
		return
	}
	p.acks <- ackWait{future: future, key: out.key}
}

func (p *Publisher) await(w ackWait) {
	select {
	case ack := <-w.future.Ok():
		if ack.Duplicate {
			p.duplicate.Add(1)
		} else {
			p.acked.Add(1)
		}
		p.flushLoss()
	case err := <-w.future.Err():
		p.failed.Add(1)
		p.lost(w.key, err)
	}
}

// lost extends the open loss interval.
func (p *Publisher) lost(key string, err error) {
	now := p.cfg.Clock()
	p.lossMu.Lock()
	if p.loss == nil {
		p.loss = &LossInterval{FromMS: now}
		p.logger.Warn("signal publication lost; history gap opened", "event", key, "error", err)
	}
	p.loss.ToMS = now
	p.loss.Count++
	p.lossMu.Unlock()
}

// flushLoss closes the open loss interval after a successful
// acknowledgment, unless Run has already returned.
func (p *Publisher) flushLoss() {
	if !p.closed.Load() {
		p.reportLoss()
	}
}

// reportLoss hands the open loss interval, if any, to OnLoss.
func (p *Publisher) reportLoss() {
	p.lossMu.Lock()
	loss := p.loss
	p.loss = nil
	p.lossMu.Unlock()
	if loss == nil {
		return
	}
	p.logger.Warn("signal publication loss interval closed",
		"from_ms", loss.FromMS, "to_ms", loss.ToMS, "lost", loss.Count)
	if p.cfg.OnLoss != nil {
		p.cfg.OnLoss(*loss)
	}
}

// Stats returns the current counters.
func (p *Publisher) Stats() PublisherStats {
	return PublisherStats{
		Enqueued:  p.enqueued.Load(),
		Acked:     p.acked.Load(),
		Duplicate: p.duplicate.Load(),
		Dropped:   p.dropped.Load(),
		Failed:    p.failed.Load(),
	}
}
