package signals

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// durable is a consumer on the server with one message in flight: while it
// holds an unacknowledged message, it delivers nothing until a reset.
type durable struct {
	mu       sync.Mutex
	floor    uint64 // the last acknowledged message
	last     uint64 // the last message of the stream
	inFlight bool
	lostAcks int   // so many acks do not arrive
	resetErr error // refuses every reset
	resets   int
}

func (d *durable) Stop()  {}
func (d *durable) Drain() {}

func (d *durable) take() jetstream.Msg {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inFlight || d.floor == d.last {
		return nil
	}
	d.inFlight = true
	return &durableMsg{durable: d, seq: d.floor + 1}
}

func (d *durable) Next(opts ...jetstream.NextOpt) (jetstream.Msg, error) {
	options := nextOptions(opts)
	var limit <-chan time.Time
	if wait := options.FieldByName("timeout").Int(); wait > 0 {
		limit = time.After(time.Duration(wait))
	}
	var ended <-chan struct{}
	if field := options.FieldByName("ctx"); !field.IsNil() {
		ended = contextOf(opts).Done()
	}
	for {
		if msg := d.take(); msg != nil {
			return msg, nil
		}
		select {
		case <-limit:
			return nil, nats.ErrTimeout
		case <-ended:
			return nil, context.Canceled
		case <-time.After(time.Millisecond):
		}
	}
}

func (d *durable) reset(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resets++
	if d.resetErr != nil {
		return d.resetErr
	}
	d.inFlight = false
	return nil
}

type durableMsg struct {
	fakeMsg
	durable *durable
	seq     uint64
}

func (m *durableMsg) Subject() string { return TypeEpoch + ".1" }
func (m *durableMsg) Data() []byte {
	_, _, data, _ := NewMarker("1", 1, 1).Encode()
	return data
}
func (m *durableMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{NumDelivered: 1, Sequence: jetstream.SequencePair{Stream: m.seq}}, nil
}
func (m *durableMsg) DoubleAck(context.Context) error {
	m.durable.mu.Lock()
	defer m.durable.mu.Unlock()
	if m.durable.lostAcks > 0 {
		m.durable.lostAcks--
		return context.DeadlineExceeded
	}
	m.durable.floor, m.durable.inFlight = m.seq, false
	return nil
}

func TestConsumeAfterAReconnect(t *testing.T) {
	refused := errors.New("refused")
	tests := []struct {
		name    string
		durable *durable
		// more messages come together with the reconnect.
		more      uint64
		reconnect bool
		want      []uint64
		resets    func(n int) bool
	}{
		{name: "a delivery was lost", durable: &durable{last: 2, inFlight: true}, reconnect: true, want: []uint64{1, 2}, resets: exactly(1)},
		{name: "an ack was lost", durable: &durable{last: 2, lostAcks: 1}, reconnect: true, want: []uint64{1, 1, 2}, resets: exactly(1)},
		{name: "nothing was lost, messages follow", durable: &durable{last: 1}, more: 2, reconnect: true, want: []uint64{1, 2, 3}, resets: exactly(0)},
		{name: "no reconnect", durable: &durable{last: 2, inFlight: true}, want: nil, resets: exactly(0)},
		{name: "the reset is refused again and again", durable: &durable{last: 2, inFlight: true, resetErr: refused}, reconnect: true, want: nil,
			resets: func(n int) bool { return n >= 3 }},
		{name: "a refused reset does not stop the messages", durable: &durable{last: 1, resetErr: refused}, more: 1, reconnect: true, want: []uint64{1, 2}, resets: exactly(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := tt.durable
				conn := &fakeConn{connected: func() bool { return true }}
				cfg := ConsumeConfig{
					Prefetch: 1, RetryMin: 100 * time.Millisecond, RetryMax: 5 * time.Second, AckWait: 30 * time.Second,
					Conn: conn, Reset: d.reset,
				}
				var handled []uint64
				ctx, cancel := context.WithCancel(t.Context())
				ended := make(chan error, 1)
				go func() {
					ended <- Consume(ctx, fakeConsumer{pull: d}, cfg, func(_ context.Context, _ Event, got Delivery) error {
						handled = append(handled, got.StreamSeq)
						return nil
					})
				}()
				time.Sleep(time.Second)
				if tt.reconnect {
					d.mu.Lock()
					d.last += tt.more
					d.mu.Unlock()
					conn.reconnect()
				}
				time.Sleep(5 * time.Second) // well before AckWait
				cancel()
				time.Sleep(drainTimeout + time.Second)
				if err := <-ended; err != nil {
					t.Errorf("Consume() = %v", err)
				}
				if !slices.Equal(handled, tt.want) {
					t.Errorf("handled %v, want %v", handled, tt.want)
				}
				if !tt.resets(d.resets) {
					t.Errorf("%d resets", d.resets)
				}
				// A process that gave the consumer up must leave it alone.
				before := d.resets
				if n := conn.reconnect(); n != 0 {
					t.Errorf("%d listeners after the end", n)
				}
				time.Sleep(time.Second)
				if d.resets != before {
					t.Error("reset by a process that does not consume")
				}
			})
		})
	}
}

// A server that never lets the consumer be reset delivers again by itself
// after AckWait. Until then the consumer tries, later it only waits.
func TestConsumeStopsResetting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &durable{last: 1, inFlight: true, resetErr: errors.New("refused")}
		conn := &fakeConn{connected: func() bool { return true }}
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() {
			ended <- Consume(ctx, fakeConsumer{pull: d}, ConsumeConfig{
				Prefetch: 1, RetryMin: 100 * time.Millisecond, RetryMax: 5 * time.Second, AckWait: 30 * time.Second, Conn: conn, Reset: d.reset,
			}, func(context.Context, Event, Delivery) error { return nil })
		}()
		time.Sleep(time.Second)
		conn.reconnect()
		time.Sleep(40 * time.Second)
		tried := d.resets
		time.Sleep(time.Minute)
		if tried == 0 || d.resets != tried {
			t.Errorf("%d resets within AckWait, %d in all", tried, d.resets)
		}
		cancel()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	})
}

func exactly(want int) func(int) bool { return func(n int) bool { return n == want } }
