package signals

import (
	"context"
	"errors"
	"reflect"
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
	pull *fakePull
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
	limited := hasMaxWait(opts)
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

// hasMaxWait applies the options as the library does. Their target type is
// not exported, hence the reflection; a renamed field panics.
func hasMaxWait(opts []jetstream.NextOpt) bool {
	for _, opt := range opts {
		apply := reflect.ValueOf(opt)
		target := reflect.New(apply.Type().In(0).Elem())
		apply.Call([]reflect.Value{target})
		if target.Elem().FieldByName("timeout").Int() > 0 {
			return true
		}
	}
	return false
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
			err = Consume(t.Context(), fakeConsumer{pull: pull}, consumeConfig(pull.connected), func(context.Context, Event, Delivery) error {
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

func TestConsumeRequiresConnected(t *testing.T) {
	err := Consume(t.Context(), fakeConsumer{pull: &fakePull{}}, consumeConfig(nil), func(context.Context, Event, Delivery) error { return nil })
	if err == nil {
		t.Fatal("a configuration without Connected was accepted")
	}
}

func consumeConfig(connected func() bool) ConsumeConfig {
	return ConsumeConfig{
		Prefetch: 1, RetryMin: time.Millisecond, RetryMax: time.Millisecond, AckWait: time.Second, Connected: connected,
	}
}
