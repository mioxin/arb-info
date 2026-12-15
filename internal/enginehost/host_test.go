package enginehost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/topology"
)

type sink struct {
	mu   sync.Mutex
	muts []engine.Mutation
	part []string
}

func (s *sink) Publish(m engine.Mutation, partition string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.muts = append(s.muts, m)
	s.part = append(s.part, partition)
	return nil
}

func (s *sink) snapshot() ([]engine.Mutation, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]engine.Mutation(nil), s.muts...), append([]string(nil), s.part...)
}

func bookState(venue string, now int64, bid, ask string) book.State {
	src := now
	return book.State{
		Type: "book.state.v1", Mode: "synthetic", Venue: venue, Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1,
		Epoch: venue, BookVersion: now, SourceTimeMS: &src, ReceivedAtMS: now, Quality: book.QualityReady,
		Bids: []book.Level{{Price: bid, Quantity: "50"}}, Asks: []book.Level{{Price: ask, Quantity: "50"}},
	}
}

func TestHostRoutesBooksSweepsAndRefreshesEveryEngine(t *testing.T) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	var now atomic.Int64
	now.Store(10_000)
	instances, err := topo.Instances("ep", func() int64 { return now.Load() })
	if err != nil {
		t.Fatal(err)
	}
	out := &sink{}
	h, err := New(Config{Instances: instances, Sink: out, Sweep: 10 * time.Millisecond, BookBuffer: 8})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- h.Run(ctx) }()
	defer func() { cancel(); <-done }()

	wait := func(n int) []engine.Mutation {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			muts, _ := out.snapshot()
			if len(muts) >= n {
				return muts
			}
			if time.Now().After(deadline) {
				t.Fatalf("got %d mutations, want %d", len(muts), n)
			}
			time.Sleep(time.Millisecond)
		}
	}

	h.Book(bookState("binance", now.Load(), "98", "100"))
	h.Book(bookState("bybit", now.Load(), "103", "104"))
	muts := wait(3) // one upsert per view
	_, parts := out.snapshot()
	views := map[string]bool{}
	for i, m := range muts[:3] {
		up, ok := m.(engine.Upsert)
		if !ok || parts[i] != "synthetic_BTC" {
			t.Fatalf("mutation %d = %T on %s", i, m, parts[i])
		}
		views[up.Signal.PresetVersion+"|"+up.Signal.RequestedQuote] = true
		if !strings.HasPrefix(up.Signal.EpisodeID, "ep.synthetic_BTC.") {
			t.Fatalf("episode id %s lacks the host prefix", up.Signal.EpisodeID)
		}
	}
	if len(views) != 3 {
		t.Fatalf("views %v, want three", views)
	}

	h.RequestRefresh()
	muts = wait(6)
	for _, m := range muts[3:6] {
		if up, ok := m.(engine.Upsert); !ok || up.Signal.Revision != 2 {
			t.Fatalf("refresh produced %+v, want revision 2 upserts", m)
		}
	}

	now.Add(60_000) // books go stale: the sweep withdraws every episode
	muts = wait(9)
	for _, m := range muts[6:9] {
		if w, ok := m.(engine.Withdrawal); !ok || w.Reason != engine.ReasonStaleBook {
			t.Fatalf("sweep produced %+v, want stale withdrawals", m)
		}
	}
}

func TestBookBufferOverflowIsCounted(t *testing.T) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	instances, _ := topo.Instances("ep", func() int64 { return 0 })
	h, err := New(Config{Instances: instances, Sink: &sink{}, Sweep: time.Second, BookBuffer: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Book(bookState("binance", 1, "1", "2")) || h.Book(bookState("binance", 2, "1", "2")) {
		t.Fatal("a buffer of one must accept one state and refuse the next")
	}
	if h.DroppedBooks() != 1 {
		t.Fatalf("dropped %d", h.DroppedBooks())
	}
}

// TestReannouncedBookIsSkipped checks that an already-applied book state
// (same venue, epoch and book_version) gives no new revision, while the
// next version, or the same version under a new epoch, is applied.
func TestReannouncedBookIsSkipped(t *testing.T) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	instances, err := topo.Instances("ep", func() int64 { return 10_000 })
	if err != nil {
		t.Fatal(err)
	}
	out := &sink{}
	h, err := New(Config{Instances: instances, Sink: out, Sweep: time.Hour, BookBuffer: 8})
	if err != nil {
		t.Fatal(err)
	}
	binance, bybit := bookState("binance", 10_000, "98", "100"), bookState("bybit", 10_000, "103", "104")
	expect := func(step string, total int, revision int64) {
		t.Helper()
		muts, _ := out.snapshot()
		if len(muts) != total {
			t.Fatalf("%s: %d mutations, want %d", step, len(muts), total)
		}
		for _, m := range muts[total-3:] {
			if up, ok := m.(engine.Upsert); !ok || up.Signal.Revision != revision {
				t.Fatalf("%s produced %+v, want revision %d upserts", step, m, revision)
			}
		}
	}
	h.apply(binance)
	h.apply(bybit)
	expect("first announce", 3, 1)
	h.apply(binance)
	h.apply(bybit)
	expect("re-announce", 3, 1)
	h.apply(bookState("binance", 10_001, "98", "100"))
	expect("new version", 6, 2)
	reconnected := bookState("binance", 10_001, "98", "100")
	reconnected.Epoch = "binance-r1"
	h.apply(reconnected)
	expect("same version, new epoch", 9, 3)
}

// TestAcquireReleaseAndRefreshOnePartition checks the runtime commands:
// an acquired partition gets fresh engines (the re-announced books apply
// again, under the new epoch), a released one ignores its books, and
// commands fail once the host stopped.
func TestAcquireReleaseAndRefreshOnePartition(t *testing.T) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	clock := func() int64 { return 10_000 }
	out := &sink{}
	h, err := New(Config{Sink: out, Sweep: time.Hour, BookBuffer: 8})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- h.Run(ctx) }()

	books := func() {
		h.Book(bookState("binance", 10_000, "98", "100"))
		h.Book(bookState("bybit", 10_000, "103", "104"))
		// Once the buffer is empty the last book was received; the next
		// command round trip waits until it was applied.
		for len(h.books) > 0 {
			time.Sleep(time.Millisecond)
		}
		if err := h.Refresh(ctx, "none"); err != nil {
			t.Fatal(err)
		}
	}
	acquire := func(epoch string) {
		t.Helper()
		ins, err := topo.InstancesFor("synthetic:BTC", epoch, clock)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Acquire(ctx, "synthetic_BTC", ins); err != nil {
			t.Fatal(err)
		}
	}
	upserts := func(from int) (n int, prefix string) {
		muts, _ := out.snapshot()
		for _, m := range muts[from:] {
			if up, ok := m.(engine.Upsert); ok {
				n++
				prefix, _, _ = strings.Cut(up.Signal.EpisodeID, ".")
			}
		}
		return n, prefix
	}

	books()
	if n, _ := upserts(0); n != 0 {
		t.Fatalf("%d upserts before any acquire", n)
	}
	acquire("7")
	books()
	if n, p := upserts(0); n != 3 || p != "7" {
		t.Fatalf("after acquire: %d upserts with epoch %q, want 3 with 7", n, p)
	}
	if err := h.Refresh(ctx, "synthetic_BTC"); err != nil {
		t.Fatal(err)
	}
	if n, _ := upserts(3); n != 3 {
		t.Fatalf("refresh republished %d, want 3", n)
	}
	if err := h.Release(ctx, "synthetic_BTC"); err != nil {
		t.Fatal(err)
	}
	books()
	if n, _ := upserts(6); n != 0 {
		t.Fatalf("released partition produced %d upserts", n)
	}
	acquire("8")
	books()
	if n, p := upserts(6); n != 3 || p != "8" {
		t.Fatalf("re-acquire: %d upserts with epoch %q, want the same books applied again under 8", n, p)
	}
	if err := h.Acquire(ctx, "other", nil); err != nil {
		t.Fatal(err) // an empty acquire of another partition is allowed
	}
	ins, _ := topo.InstancesFor("synthetic:BTC", "9", clock)
	if err := h.Acquire(ctx, "wrong", ins); err == nil {
		t.Fatal("instances of another partition must be rejected")
	}

	cancel()
	<-done
	if err := h.Release(context.Background(), "synthetic_BTC"); !errors.Is(err, ErrStopped) {
		t.Fatalf("command after stop: %v, want ErrStopped", err)
	}
}
