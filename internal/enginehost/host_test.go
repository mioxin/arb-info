package enginehost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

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
	h, err := New(Config{Instances: instances, Sink: out, Sweep: 10 * time.Millisecond})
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

// TestWaitingBooks lets states wait, as in an overload, and then serves them
// all. The demo topology has three views, so every change gives three
// mutations.
func TestWaitingBooks(t *testing.T) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	now := int64(10_000)
	instances, err := topo.Instances("ep", func() int64 { return now })
	if err != nil {
		t.Fatal(err)
	}
	out := &sink{}
	h, err := New(Config{Instances: instances, Sink: out, Sweep: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// serve returns the mutations of everything that waits.
	serve := func(want int) []engine.Mutation {
		t.Helper()
		before, _ := out.snapshot()
		for st, ok := h.input.take(); ok; st, ok = h.input.take() {
			h.apply(st)
		}
		muts, _ := out.snapshot()
		if muts = muts[len(before):]; len(muts) != want {
			t.Fatalf("%d mutations, want %d: %+v", len(muts), want, muts)
		}
		return muts
	}
	counters := func(merged, late uint64) {
		t.Helper()
		if h.MergedBooks() != merged || h.LateBooks() != late {
			t.Fatalf("%d merged and %d late, want %d and %d", h.MergedBooks(), h.LateBooks(), merged, late)
		}
	}

	h.Book(bookState("binance", 10_000, "98", "100"))
	h.Book(bookState("bybit", 10_000, "103", "104"))
	episodes := map[string]bool{}
	for _, m := range serve(3) {
		episodes[m.(engine.Upsert).Signal.EpisodeID] = true
	}

	// Ready states merge, and the episode goes on.
	h.Book(bookState("binance", 10_001, "98", "100"))
	h.Book(bookState("binance", 10_002, "98", "100"))
	for _, m := range serve(3) {
		if up := m.(engine.Upsert).Signal; !episodes[up.EpisodeID] || up.Revision != 2 || up.Buy.BookVersion != 10_002 {
			t.Fatalf("merged states gave %+v, want revision 2 with the latest book", up)
		}
	}
	counters(1, 0)

	// An invalid book between two ready ones ends the episode.
	invalid := bookState("binance", 10_003, "98", "100")
	invalid.Quality, invalid.Reason, invalid.Bids, invalid.Asks = book.QualityInvalid, "gap", nil, nil
	h.Book(invalid)
	h.Book(bookState("binance", 10_004, "98", "100"))
	h.Book(bookState("binance", 10_005, "98", "100"))
	muts := serve(6)
	for _, m := range muts[:3] {
		if w, ok := m.(engine.Withdrawal); !ok || !episodes[w.EpisodeID] || w.Reason != engine.ReasonInvalidBook {
			t.Fatalf("the invalid book gave %+v, want a withdrawal of the first episode", m)
		}
	}
	for _, m := range muts[3:] {
		if up, ok := m.(engine.Upsert); !ok || episodes[up.Signal.EpisodeID] || up.Signal.Revision != 1 {
			t.Fatalf("the book after it gave %+v, want a new episode", m)
		}
	}
	counters(2, 0)

	// Exactly max_age_ms old is in time. One more is late, once for all views,
	// and its repetition is not counted again.
	now = 12_006
	h.Book(bookState("binance", 10_006, "98", "100"))
	serve(3) // the other leg expired
	counters(2, 0)
	late := bookState("binance", 10_005, "98", "100")
	late.BookVersion = 10_007
	h.Book(late)
	serve(0)
	h.Book(late)
	serve(0)
	counters(2, 1)
	// An invalid state gives no signal at any age.
	invalid = bookState("binance", 10_005, "98", "100")
	invalid.BookVersion, invalid.Quality, invalid.Reason = 10_008, book.QualityInvalid, "gap"
	h.Book(invalid)
	serve(0)
	counters(2, 1)

	// A state that waits while its partition is released gives nothing.
	h.Book(bookState("binance", now, "98", "100"))
	h.Book(bookState("bybit", now, "103", "104"))
	h.run(command{partition: "synthetic_BTC", release: true})
	serve(0)
	counters(2, 1)

	// The delay counts each ready state that an engine took, also the late
	// one: not the merged, invalid and repeated ones, nor those of a released
	// partition.
	var delay dto.Metric
	if err := h.bookDelay.Write(&delay); err != nil {
		t.Fatal(err)
	}
	if got := delay.GetHistogram().GetSampleCount(); got != 6 {
		t.Fatalf("%d measured delays, want 6", got)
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
	h, err := New(Config{Instances: instances, Sink: out, Sweep: time.Hour})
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
	h, err := New(Config{Sink: out, Sweep: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- h.Run(ctx) }()

	books := func() {
		h.Book(bookState("binance", 10_000, "98", "100"))
		h.Book(bookState("bybit", 10_000, "103", "104"))
		// Once nothing waits the host has the last book; the next command
		// round trip waits until it was applied.
		waiting := func() int {
			h.input.mu.Lock()
			defer h.input.mu.Unlock()
			return len(h.input.waiting)
		}
		for waiting() > 0 {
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
