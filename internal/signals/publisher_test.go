package signals

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/engine"
)

type future struct {
	msg *nats.Msg
	ok  chan *jetstream.PubAck
	err chan error
}

func (f *future) Ok() <-chan *jetstream.PubAck { return f.ok }
func (f *future) Err() <-chan error            { return f.err }
func (f *future) Msg() *nats.Msg               { return f.msg }

// fakeJS acknowledges or fails every async publish according to fail.
type fakeJS struct {
	jetstream.JetStream
	mu   sync.Mutex
	fail bool
	sent []string
}

func (j *fakeJS) PublishMsgAsync(m *nats.Msg, _ ...jetstream.PublishOpt) (jetstream.PubAckFuture, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f := &future{msg: m, ok: make(chan *jetstream.PubAck, 1), err: make(chan error, 1)}
	if j.fail {
		f.err <- errors.New("no responders")
	} else {
		j.sent = append(j.sent, m.Header.Get(jetstream.MsgIDHeader))
		f.ok <- &jetstream.PubAck{Stream: StreamName}
	}
	return f, nil
}

func (j *fakeJS) setFail(v bool) { j.mu.Lock(); j.fail = v; j.mu.Unlock() }
func (j *fakeJS) sentIDs() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.sent...)
}

func upsertMutation(rev int64) engine.Mutation {
	return engine.Upsert{Type: TypeUpsert, Epoch: "e", Signal: engine.Signal{
		EpisodeID: "ep", Revision: rev, PresetVersion: "p", RequestedQuote: "100",
	}}
}

func TestPublishDropsTheOldestWhenTheQueueIsFull(t *testing.T) {
	js := &fakeJS{}
	var losses []LossInterval
	p, err := NewPublisher(js, PublisherConfig{QueueSize: 2, StallWait: time.Second, Clock: func() int64 { return 7 },
		OnLoss: func(l LossInterval) { losses = append(losses, l) }})
	if err != nil {
		t.Fatal(err)
	}
	for rev := int64(1); rev <= 4; rev++ { // Run is not started: the queue fills
		if err := p.Publish(upsertMutation(rev), "BTC"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- p.Run(ctx, time.Second) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(js.sentIDs()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if got := js.sentIDs(); len(got) != 2 || got[0] != "ep/3" || got[1] != "ep/4" {
		t.Fatalf("sent %v, want the two freshest revisions", got)
	}
	st := p.Stats()
	if st.Dropped != 2 || st.Acked != 2 {
		t.Fatalf("stats %s", st)
	}
	if len(losses) != 1 || losses[0].Count != 2 || losses[0].FromMS != 7 {
		t.Fatalf("losses %+v, want one interval of two dropped mutations", losses)
	}
}

func TestFailedAcksOpenOneGapClosedByTheNextSuccess(t *testing.T) {
	js := &fakeJS{fail: true}
	now := int64(100)
	var mu sync.Mutex
	var losses []LossInterval
	p, err := NewPublisher(js, PublisherConfig{QueueSize: 16, StallWait: time.Second,
		Clock:  func() int64 { mu.Lock(); defer mu.Unlock(); now += 10; return now },
		OnLoss: func(l LossInterval) { mu.Lock(); losses = append(losses, l); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- p.Run(ctx, time.Second) }()
	defer func() { cancel(); <-done }()
	wait := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("condition not reached; stats %s", p.Stats())
			}
			time.Sleep(time.Millisecond)
		}
	}
	for rev := int64(1); rev <= 3; rev++ {
		_ = p.Publish(upsertMutation(rev), "BTC")
	}
	wait(func() bool { return p.Stats().Failed == 3 })
	mu.Lock()
	if len(losses) != 0 {
		t.Fatalf("gap reported while still failing: %+v", losses)
	}
	mu.Unlock()
	js.setFail(false)
	_ = p.Publish(upsertMutation(4), "BTC")
	wait(func() bool { mu.Lock(); defer mu.Unlock(); return len(losses) == 1 })
	mu.Lock()
	defer mu.Unlock()
	if l := losses[0]; l.Count != 3 || l.FromMS >= l.ToMS {
		t.Fatalf("loss interval %+v, want three failures over a time range", l)
	}
}

func TestShutdownSendsTheQueueAndReportsTheOpenGap(t *testing.T) {
	js := &fakeJS{fail: true}
	var mu sync.Mutex
	var losses []LossInterval
	p, err := NewPublisher(js, PublisherConfig{QueueSize: 8, StallWait: time.Second, Clock: func() int64 { return 1 },
		OnLoss: func(l LossInterval) { mu.Lock(); losses = append(losses, l); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	for rev := int64(1); rev <= 3; rev++ {
		_ = p.Publish(upsertMutation(rev), "BTC")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // stop before Run reads anything: the queue must still be sent
	if err := p.Run(ctx, time.Second); err != nil {
		t.Fatal(err)
	}
	if st := p.Stats(); st.Failed != 3 {
		t.Fatalf("stats %s, want the three queued mutations attempted", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(losses) != 1 || losses[0].Count != 3 {
		t.Fatalf("losses %+v, want the open interval reported at shutdown", losses)
	}
}
