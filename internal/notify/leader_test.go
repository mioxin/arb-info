package notify

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
)

func testLease(start time.Time) (*Lease, *logBuffer, *atomic.Int64) {
	logs, stale := &logBuffer{}, &atomic.Int64{}
	return newLease(start, staleAfter, stale, slog.New(slog.NewTextHandler(logs, nil))), logs, stale
}

// TestLeaseSlowCheck: a liveness check that takes 0.9 s keeps the lease
// valid throughout.
func TestLeaseSlowCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, _, stale := testLease(time.Now())
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			l.keepAlive(ctx, cancel, func(c context.Context) error {
				time.Sleep(900 * time.Millisecond)
				return nil
			}, checkEvery, checkTimeout)
		}()
		for range 100 {
			time.Sleep(100 * time.Millisecond)
			if !l.Valid() {
				t.Fatalf("lease invalid at %s with slow but successful checks", time.Now())
			}
		}
		if ctx.Err() != nil || stale.Load() != 0 {
			t.Fatal("a slow check ended the term or counted as stale")
		}
		cancel()
		<-done
	})
}

// TestLeaseFailedCheck: a failed check ends the term.
func TestLeaseFailedCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, logs, _ := testLease(time.Now())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		go l.keepAlive(ctx, cancel, func(context.Context) error {
			calls++
			if calls == 3 {
				return errors.New("connection reset")
			}
			return nil
		}, checkEvery, checkTimeout)
		<-ctx.Done()
		if calls != 3 || !strings.Contains(logs.String(), "leader.lost") {
			t.Fatalf("term ended after %d checks; logs %q", calls, logs.String())
		}
	})
}

// TestLeaseStale: a stalled period (a frozen process whose session
// survived) blocks work without ending the term, and is logged as
// leader.stale when liveness is proven again.
func TestLeaseStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, logs, stale := testLease(time.Now())
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		go l.keepAlive(ctx, cancel, func(context.Context) error {
			calls++
			if calls == 2 {
				time.Sleep(3 * time.Second) // frozen; the check then succeeds
			}
			return nil
		}, checkEvery, checkTimeout)
		time.Sleep(4500 * time.Millisecond) // the frozen check runs from 2 s to 5 s
		synctest.Wait()
		if l.Valid() {
			t.Fatal("lease valid during the stall")
		}
		var waited atomic.Bool
		go func() {
			if err := l.Wait(ctx); err == nil {
				waited.Store(true)
			}
		}()
		synctest.Wait()
		if waited.Load() || ctx.Err() != nil {
			t.Fatal("work proceeded, or the term ended, while the lease was stale")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !waited.Load() || ctx.Err() != nil || stale.Load() != 1 || !strings.Contains(logs.String(), "leader.stale") {
			t.Fatalf("after the stall: waited %v, ended %v, stale %d, logs %q", waited.Load(), ctx.Err() != nil, stale.Load(), logs.String())
		}
		cancel()
	})
}

// electorPair builds two electors on the test database.
func electorPair(t *testing.T, f *fixture) [2]*Elector {
	t.Helper()
	var out [2]*Elector
	for i := range out {
		out[i] = NewElector(f.db.Config().ConnConfig, &Stats{}, slog.New(slog.NewTextHandler(testWriter{t}, nil)).With("elector", i))
	}
	return out
}

// campaign runs the elector until the test ends; lead blocks for the term.
func campaign(t *testing.T, e *Elector) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.Run(ctx, func(ctx context.Context, _ *Lease) error {
			<-ctx.Done()
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func waitFor(t *testing.T, within time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > within {
			t.Fatalf("%s: not within %s", what, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(start)
}

// TestElectorFailover: of two notifiers exactly one leads, and after the
// leader's lock session is terminated the standby leads within 3 s.
func TestElectorFailover(t *testing.T) {
	f := newFixture(t)
	e := electorPair(t, f)
	campaign(t, e[0])
	waitFor(t, 5*time.Second, "first leader", e[0].Leading)
	campaign(t, e[1])
	time.Sleep(3 * standbyRetry)
	if !e[0].Leading() || e[1].Leading() {
		t.Fatalf("leading: %v %v, want exactly the first", e[0].Leading(), e[1].Leading())
	}
	ctx := t.Context()
	key := leaderLockKey
	var terminated bool
	if err := f.db.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND classid = $1 AND objid = $2 AND objsubid = 1`,
		uint32(key>>32), uint32(key)).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate the lock session: %v %v", terminated, err)
	}
	took := waitFor(t, 3*time.Second, "standby takeover", e[1].Leading)
	t.Logf("standby led %s after the lock session ended", took)
	waitFor(t, time.Second, "old leader stepped down", func() bool { return !e[0].Leading() })
}

// TestElectorLockSession checks the lock session's settings: the idle
// timeout that frees the lock of a frozen holder.
func TestElectorLockSession(t *testing.T) {
	f := newFixture(t)
	e := electorPair(t, f)[0]
	conn, err := pgx.ConnectConfig(t.Context(), e.conn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var idle string
	if err := conn.QueryRow(t.Context(), `SHOW idle_session_timeout`).Scan(&idle); err != nil || idle != lockIdleTimeout {
		t.Fatalf("idle_session_timeout %q (%v), want %s", idle, err, lockIdleTimeout)
	}
}
