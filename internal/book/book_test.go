package book

import (
	"strings"
	"testing"
)

func testConfig() Config {
	return Config{
		Mode:           "synthetic",
		Venue:          "sim-a",
		Instrument:     "BTC/USDT",
		BaseAssetID:    "synthetic:BTC",
		QuoteAssetID:   "synthetic:USDT",
		CatalogVersion: 1,
		Epoch:          "book-a-1",
		SequenceKey:    "sim-a",
		MaxAgeMS:       500,
		BufferLimit:    8,
	}
}

func lvl(price, qty string) Level { return Level{Price: price, Quantity: qty} }

func mustApplySnapshot(t *testing.T, b *Book, s Snapshot, at int64) {
	t.Helper()
	if err := b.ApplySnapshot(s, at); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}
}

func mustApplyDelta(t *testing.T, b *Book, d Delta, at int64) {
	t.Helper()
	if err := b.ApplyDelta(d, at); err != nil {
		t.Fatalf("ApplyDelta: %v", err)
	}
}

func levels(pairs ...Level) []Level { return pairs }

func snapshot(id uint64, e int64, bids, asks []Level) Snapshot {
	return Snapshot{LastUpdateID: id, EventTimeMS: e, Bids: bids, Asks: asks}
}

func delta(start, end uint64, e int64, bids, asks []Level) Delta {
	return Delta{StartSeq: start, EndSeq: end, EventTimeMS: e, Bids: bids, Asks: asks}
}

func TestBridgeAfterSnapshot(t *testing.T) {
	b := New(testConfig())
	// Deltas arrive before the snapshot and must be buffered, then drained.
	// The first buffered delta straddles lastUpdateId+1 and bridges the snapshot.
	mustApplyDelta(t, b, delta(99, 102, 100, levels(lvl("99", "1")), nil), 90)
	mustApplyDelta(t, b, delta(103, 104, 110, nil, levels(lvl("101", "7"))), 100)
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 110)

	ready, reason := b.Readiness(120)
	if !ready || reason != "" {
		t.Fatalf("readiness after bridge: got %v %q", ready, reason)
	}
	st := b.State()
	if st.Quality != QualityReady || st.BookVersion != 3 {
		t.Fatalf("state: quality %s version %d", st.Quality, st.BookVersion)
	}
	if st.SourceSequence["sim-a"] != "104" {
		t.Fatalf("sequence: %v", st.SourceSequence)
	}
	wantBids := []Level{lvl("99", "1"), lvl("90", "2")}
	wantAsks := []Level{lvl("100", "1"), lvl("101", "7")}
	if diff, ok := stateDiff(st, State{Quality: QualityReady, Bids: wantBids, Asks: wantAsks, SourceTimeMS: 110, ReceivedAtMS: 100, BookVersion: 3, SourceSequence: map[string]string{"sim-a": "104"}}); !ok {
		t.Fatalf("%s", diff)
	}
}

func TestDuplicateDeltaDiscarded(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	mustApplyDelta(t, b, delta(101, 102, 70, levels(lvl("91", "1")), nil), 71)
	before := b.State().BookVersion
	mustApplyDelta(t, b, delta(99, 100, 65, levels(lvl("88", "5")), nil), 72)
	after := b.State().BookVersion
	if before != after {
		t.Fatalf("duplicate applied: version %d -> %d", before, after)
	}
	if st := b.State(); st.Bids[0].Price != "91" || st.Bids[1].Price != "90" {
		t.Fatalf("duplicate mutated bids: %v", st.Bids)
	}
}

func TestOverlapDeltaBridges(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	// Overlapping range starts before lastUpdateId+1 but ends past it.
	mustApplyDelta(t, b, delta(98, 103, 70, levels(lvl("89", "1")), nil), 71)
	st := b.State()
	if st.SourceSequence["sim-a"] != "103" {
		t.Fatalf("overlap not applied: %v", st.SourceSequence)
	}
	if st.Bids[0].Price != "90" || st.Bids[1].Price != "89" {
		t.Fatalf("bids: %v", st.Bids)
	}
}

func TestGapInvalidatesAndSnapshotRecovers(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	mustApplyDelta(t, b, delta(101, 102, 70, nil, nil), 71)
	mustApplyDelta(t, b, delta(105, 106, 80, levels(lvl("95", "1")), nil), 81)

	if ready, reason := b.Readiness(90); ready || reason != ReasonInvalidBook {
		t.Fatalf("gap not detected: %v %q", ready, reason)
	}
	st := b.State()
	if st.Quality != QualityInvalid || st.Reason != causeGap || len(st.Bids) != 0 || len(st.Asks) != 0 {
		t.Fatalf("invalid state: %+v", st)
	}

	// Late deltas from the broken stream are discarded.
	mustApplyDelta(t, b, delta(107, 108, 85, levels(lvl("96", "1")), nil), 86)
	mustApplySnapshot(t, b, snapshot(200, 100, levels(lvl("91", "3")), levels(lvl("101", "2"))), 110)
	mustApplyDelta(t, b, delta(201, 201, 120, nil, levels(lvl("102", "4"))), 121)
	if ready, reason := b.Readiness(130); !ready || reason != "" {
		t.Fatalf("recovery failed: %v %q", ready, reason)
	}
	st = b.State()
	if st.SourceSequence["sim-a"] != "201" || st.BookVersion != 5 {
		t.Fatalf("recovered state: seq %v version %d", st.SourceSequence, st.BookVersion)
	}
	if st.Bids[0].Price != "91" || st.Asks[0].Price != "101" || st.Asks[1].Price != "102" {
		t.Fatalf("recovered levels: %v %v", st.Bids, st.Asks)
	}
}

func TestBufferOverflowInvalidates(t *testing.T) {
	cfg := testConfig()
	cfg.BufferLimit = 3
	b := New(cfg)
	for i := uint64(101); i <= 104; i++ {
		if err := b.ApplyDelta(delta(i, i, int64(i), nil, nil), int64(i)); err != nil {
			t.Fatalf("delta %d: %v", i, err)
		}
	}
	if ready, reason := b.Readiness(200); ready || reason != ReasonInvalidBook {
		t.Fatalf("overflow not detected: %v %q", ready, reason)
	}
	if st := b.State(); st.Reason != causeOverflow {
		t.Fatalf("cause: %q", st.Reason)
	}
}

func TestStaleSnapshotRejected(t *testing.T) {
	b := New(testConfig())
	mustApplyDelta(t, b, delta(120, 122, 100, levels(lvl("99", "1")), nil), 90)
	// The snapshot is already behind the buffered stream: no delta can bridge.
	if err := b.ApplySnapshot(snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 110); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}
	if ready, reason := b.Readiness(120); ready || reason != ReasonInvalidBook {
		t.Fatalf("stale snapshot accepted: %v %q", ready, reason)
	}
	if st := b.State(); st.Reason != causeStaleSnapshot {
		t.Fatalf("cause: %q", st.Reason)
	}
}

func TestInterruptBlocksUntilSnapshot(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	if err := b.Interrupt("", 70); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if ready, reason := b.Readiness(80); ready || reason != ReasonInvalidBook {
		t.Fatalf("interrupt ignored: %v %q", ready, reason)
	}
	mustApplyDelta(t, b, delta(101, 101, 90, nil, nil), 91)
	if ready, _ := b.Readiness(95); ready {
		t.Fatal("delta restored a book without a snapshot")
	}
	mustApplySnapshot(t, b, snapshot(150, 100, levels(lvl("92", "1")), levels(lvl("102", "2"))), 110)
	mustApplyDelta(t, b, delta(151, 151, 110, nil, levels(lvl("103", "1"))), 115)
	if ready, reason := b.Readiness(120); !ready || reason != "" {
		t.Fatalf("no recovery: %v %q", ready, reason)
	}
}

func TestFreshnessExpiryDuringSilence(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 101, 1400, levels(lvl("91", "1")), nil), 1410)
	if ready, reason := b.Readiness(1600); !ready || reason != "" {
		t.Fatalf("fresh book blocked: %v %q", ready, reason)
	}
	// 500 ms of silence past the last event time expires readiness.
	if ready, reason := b.Readiness(1901); ready || reason != ReasonStaleBook {
		t.Fatalf("silence not expired: %v %q", ready, reason)
	}
	if ready, reason := b.Readiness(1900); !ready || reason != "" {
		t.Fatalf("boundary: %v %q", ready, reason)
	}
}

func TestZeroQuantityDeletesLevel(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2"), lvl("89", "1")), levels(lvl("100", "1"))), 60)
	mustApplyDelta(t, b, delta(101, 101, 70, levels(lvl("89", "0")), nil), 71)
	st := b.State()
	if len(st.Bids) != 1 || st.Bids[0].Price != "90" {
		t.Fatalf("zero level not deleted: %v", st.Bids)
	}
}

func TestLevelOrdering(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50,
		levels(lvl("90.5", "1"), lvl("91.25", "2"), lvl("89", "3")),
		levels(lvl("100.10", "1"), lvl("100.2", "2"), lvl("99", "3"))), 60)
	mustApplyDelta(t, b, delta(101, 101, 70, nil, nil), 71)
	st := b.State()
	if st.Bids[0].Price != "91.25" || st.Bids[1].Price != "90.5" || st.Bids[2].Price != "89" {
		t.Fatalf("bids not descending: %v", st.Bids)
	}
	if st.Asks[0].Price != "99" || st.Asks[1].Price != "100.10" || st.Asks[2].Price != "100.2" {
		t.Fatalf("asks not ascending: %v", st.Asks)
	}
}

func TestMalformedWireRejected(t *testing.T) {
	b := New(testConfig())
	err := b.ApplySnapshot(snapshot(100, 50, levels(lvl("007", "1")), levels(lvl("100", "1"))), 60)
	if err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("leading-zero price accepted: %v", err)
	}
	err = b.ApplyDelta(delta(101, 101, 60, levels(lvl("0", "1")), nil), 61)
	if err == nil || !strings.Contains(err.Error(), "price must be positive") {
		t.Fatalf("zero price accepted: %v", err)
	}
	err = b.ApplyDelta(delta(105, 101, 60, nil, nil), 61)
	if err == nil || !strings.Contains(err.Error(), "exceeds end") {
		t.Fatalf("inverted range accepted: %v", err)
	}
}

func TestEmptySideStaysNotReady(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), nil), 60)
	if ready, reason := b.Readiness(70); ready || reason != ReasonSyncing {
		t.Fatalf("empty ask side ready: %v %q", ready, reason)
	}
	if st := b.State(); st.Quality != QualityInvalid || st.Reason != "empty_side" {
		t.Fatalf("state: %+v", st)
	}
}
