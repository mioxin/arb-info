package signals

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func TestDeliveryPartition(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		want    string
		wantErr bool
	}{
		{name: "upsert", subject: "signal.upsert.v1.synthetic_BTC", want: "synthetic_BTC"},
		{name: "withdraw", subject: "signal.withdraw.v1.p-1", want: "p-1"},
		{name: "epoch marker", subject: "signal.epoch.v1.p", want: "p"},
		{name: "no partition", subject: "signal.upsert.v1.", wantErr: true},
		{name: "bare type", subject: "signal.upsert.v1", wantErr: true},
		{name: "extra token", subject: "signal.epoch.v1.p.q", wantErr: true},
		{name: "foreign subject", subject: "book.state.v1.p", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Delivery{Subject: tt.subject}.Partition()
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("Partition(%q) = %q, %v; want %q, error %v", tt.subject, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

type fakeConsumer struct {
	jetstream.Consumer
	pull jetstream.MessagesContext
}

func (c fakeConsumer) Messages(...jetstream.PullMessagesOpt) (jetstream.MessagesContext, error) {
	return c.pull, nil
}

// fakePull is a consumer's iterator. The first silent calls of Next get no
// message: one with a time limit times out, one without ends with the
// missing heartbeat. The next call gets the message, and later ones find the
// iterator closed, which ends Consume.
type fakePull struct {
	silent int
	// down says that the connection is lost for the silent calls.
	down          bool
	msg           jetstream.Msg
	unlimitedDown int // calls without a time limit while the connection was down
}

func (p *fakePull) Stop()           {}
func (p *fakePull) Drain()          {}
func (p *fakePull) connected() bool { return !p.down || p.silent == 0 }

func (p *fakePull) Next(opts ...jetstream.NextOpt) (jetstream.Msg, error) {
	limited := nextOptions(opts).FieldByName("timeout").Int() > 0
	if !limited && !p.connected() {
		p.unlimitedDown++
	}
	if p.silent > 0 {
		p.silent--
		if limited {
			return nil, nats.ErrTimeout
		}
		return nil, jetstream.ErrNoHeartbeat
	}
	if p.msg == nil {
		return nil, jetstream.ErrMsgIteratorClosed
	}
	msg := p.msg
	p.msg = nil
	return msg, nil
}

// nextOptions applies one option as the library does. Their target type is
// not exported, hence the reflection; a renamed field panics.
func nextOptions(opts []jetstream.NextOpt) reflect.Value {
	apply := reflect.ValueOf(opts[0])
	target := reflect.New(apply.Type().In(0).Elem())
	apply.Call([]reflect.Value{target})
	return target.Elem()
}

// fakeConn is a connection that reconnects when the test says so.
type fakeConn struct {
	connected func() bool
	mu        sync.Mutex
	listeners []chan nats.Status
}

func (c *fakeConn) IsConnected() bool { return c.connected() }

func (c *fakeConn) StatusChanged(...nats.Status) chan nats.Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan nats.Status, 10)
	c.listeners = append(c.listeners, ch)
	return ch
}

func (c *fakeConn) RemoveStatusListener(ch chan nats.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listeners = slices.DeleteFunc(c.listeners, func(l chan nats.Status) bool { return l == ch })
}

func (c *fakeConn) reconnect() (listeners int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.listeners {
		l <- nats.CONNECTED
	}
	return len(c.listeners)
}

type fakeMsg struct {
	jetstream.Msg
	subject string
	data    []byte
	acked   bool
}

func (m *fakeMsg) Subject() string { return m.subject }
func (m *fakeMsg) Data() []byte    { return m.data }
func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{NumDelivered: 1}, nil
}
func (m *fakeMsg) DoubleAck(context.Context) error { m.acked = true; return nil }

func TestConsumeWithoutMessages(t *testing.T) {
	tests := []struct {
		name    string
		silent  int
		down    bool
		wantErr error
	}{
		{name: "a skipped pull request is sent by the next call", silent: 1},
		{name: "an outage is waited out", silent: 5, down: true},
		{name: "a silent server on a live connection ends the consumer", silent: 5, wantErr: jetstream.ErrNoHeartbeat},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subject, _, data, err := NewMarker("1", 1, 1).Encode()
			if err != nil {
				t.Fatal(err)
			}
			msg := &fakeMsg{subject: subject, data: data}
			pull := &fakePull{silent: tt.silent, down: tt.down, msg: msg}
			handled := 0
			err = Consume(t.Context(), fakeConsumer{pull: pull}, consumeConfig(&fakeConn{connected: pull.connected}), func(context.Context, Event, Delivery) error {
				handled++
				return nil
			})
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Consume returned %v, want %v", err, tt.wantErr)
			}
			if want := tt.wantErr == nil; msg.acked != want || (handled == 1) != want {
				t.Errorf("handled %d times, acknowledged %v; want the message handled: %v", handled, msg.acked, want)
			}
			if pull.unlimitedDown > 0 {
				t.Errorf("%d calls without a time limit while the connection was down", pull.unlimitedDown)
			}
		})
	}
}

func TestConsumeRequiresConn(t *testing.T) {
	err := Consume(t.Context(), fakeConsumer{pull: &fakePull{}}, consumeConfig(nil), func(context.Context, Event, Delivery) error { return nil })
	if err == nil {
		t.Fatal("a configuration without Conn was accepted")
	}
}

func consumeConfig(conn Connection) ConsumeConfig {
	return ConsumeConfig{
		Prefetch: 1, RetryMin: time.Millisecond, RetryMax: time.Millisecond, AckWait: time.Second, Conn: conn,
		Reset: func(context.Context) error { return nil },
	}
}

// contextOf is the context of a NextContext option.
func contextOf(opts []jetstream.NextOpt) context.Context {
	field := nextOptions(opts).FieldByName("ctx")
	return *(*context.Context)(field.Addr().UnsafePointer())
}
