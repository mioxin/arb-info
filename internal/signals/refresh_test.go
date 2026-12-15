package signals

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// corePub records the time of every publish.
type corePub struct {
	mu   sync.Mutex
	at   []time.Duration
	t0   time.Time
	fail error
}

func (p *corePub) Publish(subject string, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if subject != RefreshSubject || string(data) != "{}" {
		panic("unexpected refresh message " + subject + " " + string(data))
	}
	p.at = append(p.at, time.Since(p.t0))
	return p.fail
}

func (p *corePub) sent() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Duration(nil), p.at...)
}

func TestRefresherCoalesces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pub := &corePub{t0: time.Now()}
		r := newRefresher(t, pub, func() bool { return true })

		r.Request() // sent at once
		time.Sleep(500 * time.Millisecond)
		r.Request() // deferred to the window's end
		r.Request() // coalesced into the deferred one
		time.Sleep(time.Second)
		r.Request()
		synctest.Wait()
		if got := pub.sent(); len(got) != 1 || got[0] != 0 {
			t.Fatalf("inside the window sent at %v, want [0s]", got)
		}

		time.Sleep(time.Second) // past the window's end at 2s
		synctest.Wait()
		if got := pub.sent(); len(got) != 2 || got[1] != refreshEvery {
			t.Fatalf("sent at %v, want [0s %v]", got, refreshEvery)
		}

		time.Sleep(10 * time.Second)
		r.Request() // the window has passed: sent at once
		synctest.Wait()
		if got := pub.sent(); len(got) != 3 || got[2] != 12500*time.Millisecond {
			t.Fatalf("sent at %v, want a third send at 12.5s", got)
		}
	})
}

func TestRefresherSkipsWhileInactive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pub := &corePub{t0: time.Now()}
		var active atomic.Bool
		active.Store(true)
		r := newRefresher(t, pub, active.Load)

		r.Request()
		r.Request() // trailing send at 2s
		active.Store(false)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if got := pub.sent(); len(got) != 1 {
			t.Fatalf("sent at %v; want the trailing send after shutdown skipped", got)
		}

		r.Request() // inactive and outside the window: skipped
		synctest.Wait()
		active.Store(true)
		r.Request() // a skipped request does not open a window
		synctest.Wait()
		if got := pub.sent(); len(got) != 2 || got[1] != 3*time.Second {
			t.Fatalf("sent at %v, want [0s 3s]", got)
		}
	})
}

func TestRefresherPublishErrorKeepsTheWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pub := &corePub{t0: time.Now(), fail: errors.New("nats closed")}
		r := newRefresher(t, pub, func() bool { return true })
		r.Request()
		r.Request()
		time.Sleep(refreshEvery)
		synctest.Wait()
		if got := pub.sent(); len(got) != 2 || got[1] != refreshEvery {
			t.Fatalf("sent at %v, want [0s %v]", got, refreshEvery)
		}
	})
}

func newRefresher(t *testing.T, pub CorePublisher, active func() bool) *Refresher {
	t.Helper()
	r, err := NewRefresher(pub, active, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNewRefresherRejectsMissingDependencies(t *testing.T) {
	active := func() bool { return true }
	if _, err := NewRefresher(nil, active, nil); err == nil {
		t.Error("accepted a nil connection")
	}
	if _, err := NewRefresher(&corePub{}, nil, nil); err == nil {
		t.Error("accepted a nil activity check")
	}
}
