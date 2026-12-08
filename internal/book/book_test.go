package book

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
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

func labeledSnapshot(epoch string, id uint64, e int64, bids, asks []Level) Snapshot {
	s := snapshot(id, e, bids, asks)
	s.Epoch = epoch
	return s
}

func labeledDelta(epoch string, start, end uint64, e int64, bids, asks []Level) Delta {
	d := delta(start, end, e, bids, asks)
	d.Epoch = epoch
	return d
}

func delta(start, end uint64, e int64, bids, asks []Level) Delta {
	return Delta{StartSeq: start, EndSeq: end, EventTimeMS: e, Bids: bids, Asks: asks}
}

func readyState(ver int64, bids, asks []Level, seq string, time, recv int64) json.RawMessage {
	c := testConfig()
	st := State{Type: "book.state.v1", Mode: c.Mode, Venue: c.Venue, Instrument: c.Instrument,
		BaseAssetID: c.BaseAssetID, QuoteAssetID: c.QuoteAssetID, CatalogVersion: c.CatalogVersion,
		Epoch: c.Epoch, Quality: QualityReady, BookVersion: ver, Bids: bids, Asks: asks,
		SourceSequence: map[string]string{"u": seq}, ReceivedAtMS: recv}
	st.SourceTimeMS = &time
	raw, err := json.Marshal(st)
	if err != nil {
		panic(err)
	}
	return raw
}

func TestBridgeAfterSnapshot(t *testing.T) {
	b := New(testConfig())
	// The first buffered delta straddles lastUpdateId+1 and bridges the snapshot.
	mustApplyDelta(t, b, delta(99, 102, 1000, levels(lvl("99", "1")), nil), 1005)
	mustApplyDelta(t, b, delta(103, 104, 1100, nil, levels(lvl("101", "7"))), 1105)
	mustApplySnapshot(t, b, snapshot(100, 1005, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1110)

	ready, reason := b.Readiness(1120)
	if !ready || reason != "" {
		t.Fatalf("readiness after bridge: got %v %q", ready, reason)
	}
	st := b.State()
	if st.Quality != QualityReady || st.BookVersion != 4 {
		t.Fatalf("state: quality %s version %d", st.Quality, st.BookVersion)
	}
	if st.SourceSequence["u"] != "104" {
		t.Fatalf("sequence: %v", st.SourceSequence)
	}
	want := readyState(4,
		levels(lvl("99", "1"), lvl("90", "2")),
		levels(lvl("100", "1"), lvl("101", "7")), "104", 1100, 1105)
	if diff, ok := stateDiff(st, want); !ok {
		t.Fatalf("%s", diff)
	}
}

func TestDuplicateDeltaDiscarded(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	mustApplyDelta(t, b, delta(101, 102, 70, levels(lvl("91", "1")), nil), 71)
	before := b.State().BookVersion
	mustApplyDelta(t, b, delta(99, 100, 65, levels(lvl("88", "5")), nil), 72)
	if after := b.State().BookVersion; before != after {
		t.Fatalf("duplicate applied: version %d -> %d", before, after)
	}
	st := b.State()
	if st.Bids[0].Price != "91" || st.Bids[1].Price != "90" {
		t.Fatalf("duplicate mutated bids: %v", st.Bids)
	}
	if st.SourceTimeMS == nil || *st.SourceTimeMS != 70 {
		t.Fatalf("duplicate renewed freshness: %v", st.SourceTimeMS)
	}
}

func TestDrainDuplicateDoesNotRollBack(t *testing.T) {
	b := New(testConfig())
	// A buffered range the applied ID already covers must be dropped, never
	// re-applied: the book cannot move backward to an older end ID.
	mustApplyDelta(t, b, delta(101, 105, 1000, levels(lvl("91", "1")), nil), 1005)
	mustApplyDelta(t, b, delta(101, 103, 1010, levels(lvl("92", "9")), nil), 1015)
	mustApplySnapshot(t, b, snapshot(100, 995, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1020)
	st := b.State()
	if st.SourceSequence["u"] != "105" {
		t.Fatalf("sequence rolled back: %v", st.SourceSequence)
	}
	if st.BookVersion != 3 {
		t.Fatalf("duplicate re-applied: version %d", st.BookVersion)
	}
	if st.Bids[0].Price != "91" || len(st.Bids) != 2 {
		t.Fatalf("stale quantities restored: %v", st.Bids)
	}
}

func TestMaxSequenceDoesNotWrap(t *testing.T) {
	b := New(testConfig())
	mustApplyDelta(t, b, delta(101, math.MaxUint64, 1000, levels(lvl("91", "1")), nil), 1005)
	mustApplySnapshot(t, b, snapshot(100, 995, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	st := b.State()
	if st.SourceSequence["u"] != fmt.Sprint(uint64(math.MaxUint64)) {
		t.Fatalf("sequence: %v", st.SourceSequence)
	}
	// Any further range is already covered: a duplicate must not wrap the
	// ceiling into a spurious bridge.
	mustApplyDelta(t, b, delta(math.MaxUint64-1, math.MaxUint64, 1010, levels(lvl("93", "1")), nil), 1015)
	if b.State().BookVersion != 3 {
		t.Fatal("duplicate at the sequence ceiling was applied")
	}
}

func TestOverlapDeltaBridges(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	mustApplyDelta(t, b, delta(98, 103, 70, levels(lvl("89", "1")), nil), 71)
	st := b.State()
	if st.SourceSequence["u"] != "103" {
		t.Fatalf("overlap not applied: %v", st.SourceSequence)
	}
	if st.Bids[0].Price != "90" || st.Bids[1].Price != "89" {
		t.Fatalf("bids: %v", st.Bids)
	}
}

func TestGapInvalidatesAndSnapshotRecovers(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 102, 1100, nil, nil), 1110)
	mustApplyDelta(t, b, delta(105, 106, 1200, levels(lvl("95", "1")), nil), 1210)

	if ready, reason := b.Readiness(1220); ready || reason != ReasonInvalidBook {
		t.Fatalf("gap not detected: %v %q", ready, reason)
	}
	st := b.State()
	if st.Quality != QualityInvalid || st.Reason != causeGap || len(st.Bids) != 0 || len(st.Asks) != 0 {
		t.Fatalf("invalid state: %+v", st)
	}
	if st.SourceSequence["u"] != "102" || st.SourceTimeMS == nil || *st.SourceTimeMS != 1100 {
		t.Fatalf("invalid state lost source metadata: %+v", st)
	}

	mustApplyDelta(t, b, delta(107, 108, 1250, levels(lvl("96", "1")), nil), 1260)
	mustApplySnapshot(t, b, snapshot(200, 1300, levels(lvl("91", "3")), levels(lvl("101", "2"))), 1310)
	mustApplyDelta(t, b, delta(201, 201, 1400, nil, levels(lvl("102", "4"))), 1410)
	if ready, reason := b.Readiness(1420); !ready || reason != "" {
		t.Fatalf("recovery failed: %v %q", ready, reason)
	}
	st = b.State()
	if st.SourceSequence["u"] != "201" || st.BookVersion != 6 {
		t.Fatalf("recovered state: seq %v version %d", st.SourceSequence, st.BookVersion)
	}
	if st.Bids[0].Price != "91" || st.Asks[0].Price != "101" || st.Asks[1].Price != "102" {
		t.Fatalf("recovered levels: %v %v", st.Bids, st.Asks)
	}
}

func TestRestartBridgesBufferedNewGeneration(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 102, 1100, nil, nil), 1110)
	mustApplyDelta(t, b, delta(105, 106, 1200, nil, nil), 1210)
	// The reconnected stream's first event arrives while the replacement
	// snapshot is in flight: it must be buffered and bridge, not dropped.
	mustApplyDelta(t, b, delta(201, 201, 1300, levels(lvl("94", "1")), nil), 1310)
	mustApplySnapshot(t, b, snapshot(200, 1290, levels(lvl("91", "3")), levels(lvl("101", "2"))), 1320)
	ready, reason := b.Readiness(1330)
	if !ready || reason != "" {
		t.Fatalf("buffered new-generation delta did not bridge: %v %q", ready, reason)
	}
	st := b.State()
	if st.SourceSequence["u"] != "201" {
		t.Fatalf("sequence: %v", st.SourceSequence)
	}
	if st.Bids[0].Price != "94" {
		t.Fatalf("bridged level missing: %v", st.Bids)
	}
}

func TestBufferOverflowInvalidates(t *testing.T) {
	cfg := testConfig()
	cfg.BufferLimit = 3
	b := New(cfg)
	for i := uint64(101); i <= 104; i++ {
		if err := b.ApplyDelta(delta(i, i, int64(1000+i), nil, nil), int64(1005+i)); err != nil {
			t.Fatalf("delta %d: %v", i, err)
		}
	}
	if ready, reason := b.Readiness(1200); ready || reason != ReasonInvalidBook {
		t.Fatalf("overflow not detected: %v %q", ready, reason)
	}
	if st := b.State(); st.Reason != causeOverflow || st.BookVersion != 2 {
		t.Fatalf("overflow state: %+v", st)
	}
}

func TestStaleSnapshotRejected(t *testing.T) {
	b := New(testConfig())
	mustApplyDelta(t, b, delta(120, 122, 1000, levels(lvl("99", "1")), nil), 1005)
	// The snapshot is already behind the buffered stream: no delta can bridge.
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 110)
	if ready, reason := b.Readiness(120); ready || reason != ReasonInvalidBook {
		t.Fatalf("stale snapshot accepted: %v %q", ready, reason)
	}
	if st := b.State(); st.Reason != causeStaleSnapshot {
		t.Fatalf("cause: %q", st.Reason)
	}
}

func TestInterruptBlocksUntilSnapshot(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	if err := b.Interrupt("", ""); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if ready, reason := b.Readiness(1110); ready || reason != ReasonInvalidBook {
		t.Fatalf("interrupt ignored: %v %q", ready, reason)
	}
	// Stream events keep buffering for the replacement snapshot.
	mustApplyDelta(t, b, delta(101, 101, 1150, levels(lvl("92", "1")), nil), 1160)
	if ready, _ := b.Readiness(1165); ready {
		t.Fatal("a buffered event made the book ready without a snapshot")
	}
	mustApplySnapshot(t, b, snapshot(150, 1200, levels(lvl("92", "1")), levels(lvl("102", "2"))), 1210)
	mustApplyDelta(t, b, delta(151, 151, 1250, nil, levels(lvl("103", "1"))), 1255)
	if ready, reason := b.Readiness(1260); !ready || reason != "" {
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
	if ready, reason := b.Readiness(1900); !ready || reason != "" {
		t.Fatalf("inclusive boundary must stay fresh: %v %q", ready, reason)
	}
	if ready, reason := b.Readiness(1901); ready || reason != ReasonStaleBook {
		t.Fatalf("silence not expired: %v %q", ready, reason)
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

func TestDeleteLastAskBlocksCalculations(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 101, 1100, nil, levels(lvl("100", "0"))), 1110)
	if ready, reason := b.Readiness(1200); ready || reason != ReasonEmptySide {
		t.Fatalf("empty book still eligible: %v %q", ready, reason)
	}
	st := b.State()
	if st.Quality != QualityInvalid || st.Reason != ReasonEmptySide || len(st.Asks) != 0 {
		t.Fatalf("state and readiness disagree: %+v", st)
	}
}

func TestPriceIdentityAcrossSpellings(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90.00", "2")), levels(lvl("100.00", "1"))), 60)
	// Equivalent spellings address the same level; they must never fork it.
	mustApplyDelta(t, b, delta(101, 101, 70, levels(lvl("90.0", "5")), nil), 71)
	st := b.State()
	if len(st.Bids) != 1 || st.Bids[0].Price != "90.0" || st.Bids[0].Quantity != "5" {
		t.Fatalf("level forked: %v", st.Bids)
	}
	mustApplyDelta(t, b, delta(102, 102, 80, levels(lvl("90.0000", "0")), nil), 81)
	if st = b.State(); len(st.Bids) != 0 {
		t.Fatalf("delete missed the stored spelling: %v", st.Bids)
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
	err = b.ApplySnapshot(snapshot(100, 50, levels(lvl("90", "0")), levels(lvl("100", "1"))), 60)
	if err == nil || !strings.Contains(err.Error(), "snapshot quantity must be positive") {
		t.Fatalf("zero snapshot size accepted: %v", err)
	}
}

func TestClockPolicyRejected(t *testing.T) {
	b := New(testConfig())
	err := b.ApplyDelta(delta(101, 101, 2000, nil, nil), 1000)
	if err == nil || !strings.Contains(err.Error(), "future") {
		t.Fatalf("future event time accepted: %v", err)
	}
	err = b.ApplyDelta(delta(101, 101, 0, nil, nil), 1000)
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("zero event time accepted: %v", err)
	}
	err = b.ApplySnapshot(snapshot(100, 2000, levels(lvl("90", "1")), levels(lvl("100", "1"))), 1000)
	if err == nil || !strings.Contains(err.Error(), "future") {
		t.Fatalf("future snapshot time accepted: %v", err)
	}
}

func TestEmptySideStaysNotReady(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 50, levels(lvl("90", "2")), nil), 60)
	if ready, reason := b.Readiness(70); ready || reason != ReasonSyncing {
		t.Fatalf("empty ask side ready: %v %q", ready, reason)
	}
	if st := b.State(); st.Quality != QualityInvalid || st.Reason != ReasonSyncing {
		t.Fatalf("state: %+v", st)
	}
}

func TestOriginalBinanceFramesDecode(t *testing.T) {
	var delta Event
	raw := `{"e":"depthUpdate","E":1500,"s":"BTCUSDT","U":101,"u":102,"b":[["99.50000000","1.00000000"]],"a":[],"receivedAtMs":1510}`
	if err := json.Unmarshal([]byte(raw), &delta); err != nil {
		t.Fatalf("original depthUpdate frame rejected: %v", err)
	}
	if delta.Kind != KindDelta || delta.U != 101 || delta.UEnd != 102 || delta.E != 1500 || delta.ReceivedAtMS != 1510 {
		t.Fatalf("decoded: %+v", delta)
	}
	var snap Event
	raw = `{"lastUpdateId":100,"bids":[["90.00000000","2.00000000"]],"asks":[["100.00000000","1.00000000"]],"receivedAtMs":110}`
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatalf("original REST snapshot frame rejected: %v", err)
	}
	if snap.Kind != KindSnapshot || snap.LastUpdateID != 100 {
		t.Fatalf("decoded: %+v", snap)
	}
	var missing Event
	raw = `{"e":"depthUpdate","E":1500,"u":102,"b":[],"a":[],"receivedAtMs":1510}`
	if err := json.Unmarshal([]byte(raw), &missing); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing U silently decoded: %v", err)
	}
	var pair Event
	raw = `{"kind":"delta","U":1,"u":2,"E":10,"b":[["p","q","x"]],"a":[],"receivedAtMs":11}`
	if err := json.Unmarshal([]byte(raw), &pair); err == nil || !strings.Contains(err.Error(), "3 fields") {
		t.Fatalf("overlong wire pair accepted: %v", err)
	}
}

func TestComparatorRejectsWrongIdentity(t *testing.T) {
	got := New(testConfig()).State()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(gotJSON, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	m["instrument"] = "ETH/USDT"
	wrong, _ := json.Marshal(m)
	if diff, ok := stateDiff(got, wrong); ok {
		t.Fatalf("wrong instrument passed: %s", diff)
	} else if !strings.Contains(diff, "instrument") {
		t.Fatalf("diff lacks identity field: %s", diff)
	}
}

func TestRunRejectsOutOfRangeCheckpoint(t *testing.T) {
	c := Case{Name: "bounds", Config: testConfig(),
		Checkpoints: []Checkpoint{{AfterEvent: 1000, NowMS: 1, ExpectReady: false, ExpectReason: ReasonSyncing}}}
	events := []Event{{Kind: KindSnapshot, ReceivedAtMS: 1}}
	if _, err := Run(c, events); err == nil || !strings.Contains(err.Error(), "references event") {
		t.Fatalf("fictional checkpoint accepted: %v", err)
	}
}

func TestEmittedStatesSatisfyContractShape(t *testing.T) {
	cfg := testConfig()
	check := func(st State) {
		t.Helper()
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if v, ok := m["book_version"].(float64); !ok || v < 1 {
			t.Fatalf("book_version must be >= 1: %s", raw)
		}
		for _, side := range []string{"bids", "asks"} {
			arr, ok := m[side].([]any)
			if !ok {
				t.Fatalf("%s must be an array, not null: %s", side, raw)
			}
			for _, e := range arr {
				lvl := e.(map[string]any)
				if s, _ := lvl["price"].(string); s == "" || s[0] == '0' && len(s) > 1 && s[1] != '.' {
					t.Fatalf("invalid level price: %s", raw)
				}
			}
		}
		if _, ok := m["source_sequence"].(map[string]any); !ok {
			t.Fatalf("source_sequence must be an object: %s", raw)
		}
		if st.Quality == QualityInvalid {
			if _, ok := m["reason"]; !ok || len(m["bids"].([]any)) != 0 || len(m["asks"].([]any)) != 0 {
				t.Fatalf("invalid state shape: %s", raw)
			}
		} else {
			if _, ok := m["reason"]; ok {
				t.Fatalf("ready state carries a reason: %s", raw)
			}
			if _, ok := m["source_time_ms"].(float64); !ok {
				t.Fatalf("ready state lacks exchange time: %s", raw)
			}
			if len(m["bids"].([]any)) == 0 || len(m["asks"].([]any)) == 0 {
				t.Fatalf("ready state has an empty side: %s", raw)
			}
		}
	}
	// Pristine state, an invalidated stream and a ready book must all hold.
	check(New(cfg).State())
	broken := New(cfg)
	_ = broken.Interrupt("", "")
	check(broken.State())
	ready := New(cfg)
	mustApplySnapshot(t, ready, snapshot(100, 50, levels(lvl("90", "2")), levels(lvl("100", "1"))), 60)
	mustApplyDelta(t, ready, delta(101, 101, 70, nil, nil), 71)
	check(ready.State())
}
func TestComparatorRejectsForbiddenMemberOnReady(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 101, 1100, nil, nil), 1110)
	got := b.State()
	gotJSON, _ := json.Marshal(got)
	var m map[string]any
	_ = json.Unmarshal(gotJSON, &m)
	m["reason"] = nil
	tainted, _ := json.Marshal(m)
	if diff, ok := stateDiff(got, tainted); ok {
		t.Fatalf("ready state with reason:null passed: %s", diff)
	} else if !strings.Contains(diff, "reason") {
		t.Fatalf("diff lacks the forbidden member: %s", diff)
	}
}

func TestPublishedStatesAreStable(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	retained := b.State()
	if retained.SourceTimeMS == nil || *retained.SourceTimeMS != 1000 {
		t.Fatalf("retained clock: %v", retained.SourceTimeMS)
	}
	mustApplyDelta(t, b, delta(101, 101, 1100, nil, nil), 1110)
	if *retained.SourceTimeMS != 1000 {
		t.Fatalf("retained state mutated: %d", *retained.SourceTimeMS)
	}
}

func TestRevisionProgressesFromPristine(t *testing.T) {
	b := New(testConfig())
	pristine := b.State()
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	first := b.State()
	if pristine.BookVersion != 1 || first.BookVersion != 2 {
		t.Fatalf("pristine %d and first snapshot %d share a revision", pristine.BookVersion, first.BookVersion)
	}
}

func TestNewEpochDropsOldGeneration(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 102, 1100, nil, nil), 1110)
	if err := b.NewEpoch("book-binance-2"); err != nil {
		t.Fatalf("NewEpoch: %v", err)
	}
	if err := b.NewEpoch("book-binance-2"); err == nil {
		t.Fatal("re-entering the same epoch accepted")
	}
	st := b.State()
	if st.Quality != QualityInvalid || st.Reason != "epoch_change" || st.Epoch != "book-binance-2" {
		t.Fatalf("epoch switch state: %+v", st)
	}
	if st.SourceSequence["u"] != "" || st.SourceTimeMS != nil {
		t.Fatalf("old generation metadata leaked: %+v", st)
	}
	mustApplyDelta(t, b, labeledDelta("book-binance-2", 201, 201, 1200, levels(lvl("94", "1")), nil), 1210)
	mustApplySnapshot(t, b, labeledSnapshot("book-binance-2", 200, 1250, levels(lvl("91", "3")), levels(lvl("101", "2"))), 1260)
	ready, reason := b.Readiness(1270)
	if !ready || reason != "" {
		t.Fatalf("new generation did not bridge: %v %q", ready, reason)
	}
	if st = b.State(); st.Epoch != "book-binance-2" || st.SourceSequence["u"] != "201" {
		t.Fatalf("new generation state: %+v", st)
	}
}

func TestIncompleteDepthUpdateRejected(t *testing.T) {
	var e Event
	raw := "{\"e\":\"depthUpdate\",\"E\":1500,\"U\":101,\"u\":102,\"b\":[[\"99.5\",\"1\"]],\"receivedAtMs\":1510}"
	if err := json.Unmarshal([]byte(raw), &e); err == nil || !strings.Contains(err.Error(), "b or a side array") {
		t.Fatalf("delta without both side arrays accepted: %v", err)
	}
}
func TestOldGenerationDeliveryDropped(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 102, 1100, nil, nil), 1110)
	if err := b.NewEpoch("book-binance-2"); err != nil {
		t.Fatalf("NewEpoch: %v", err)
	}
	// A straggler still labeled with the revoked generation must be discarded
	// before any mutation, neither bridging nor buffering.
	straggler := delta(250, 250, 1150, levels(lvl("88", "9")), nil)
	straggler.Epoch = "book-binance-1"
	if err := b.ApplyDelta(straggler, 1160); err != nil {
		t.Fatalf("straggler: %v", err)
	}
	if st := b.State(); st.SourceSequence["u"] != "" || st.SourceTimeMS != nil {
		t.Fatalf("old generation mutated the book: %+v", st)
	}
	oldSnap := snapshot(150, 1200, levels(lvl("92", "1")), levels(lvl("102", "2")))
	oldSnap.Epoch = "book-binance-1"
	if err := b.ApplySnapshot(oldSnap, 1210); err != nil {
		t.Fatalf("old snapshot: %v", err)
	}
	if ready, _ := b.Readiness(1215); ready {
		t.Fatal("a revoked snapshot bridged the new generation")
	}
	// The new generation bridges normally.
	mustApplyDelta(t, b, labeledDelta("book-binance-2", 201, 201, 1250, levels(lvl("94", "1")), nil), 1255)
	mustApplySnapshot(t, b, labeledSnapshot("book-binance-2", 200, 1300, levels(lvl("91", "3")), levels(lvl("101", "2"))), 1310)
	ready, reason := b.Readiness(1320)
	if !ready || reason != "" {
		t.Fatalf("new generation did not bridge: %v %q", ready, reason)
	}
}

func TestComparatorNumericExactness(t *testing.T) {
	cfg := testConfig()
	cfg.CatalogVersion = 9007199254740991
	b := New(cfg)
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 101, 1100, nil, nil), 1110)
	got := b.State()
	if got.BookVersion != 3 {
		t.Fatalf("fixture drift: revision %d", got.BookVersion)
	}
	gotJSON, _ := json.Marshal(got)
	// One ULP off the emitted integer: float64 rounds it to equal, so only
	// exact token comparison can catch it.
	m, err := decodeExact(gotJSON)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	m["book_version"] = json.Number("3.0000000000000001")
	tainted, _ := json.Marshal(m)
	if diff, ok := stateDiff(got, tainted); ok {
		t.Fatalf("fractional revision matched an integer: %s", diff)
	} else if !strings.Contains(diff, "book_version") {
		t.Fatalf("diff lacks the numeric field: %s", diff)
	}
	m2, err := decodeExact(gotJSON)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	m2["catalog_version"] = json.Number("9007199254740991.1")
	tainted2, _ := json.Marshal(m2)
	if diff, ok := stateDiff(got, tainted2); ok {
		t.Fatalf("counter beyond the integer range matched: %s", diff)
	} else if !strings.Contains(diff, "catalog_version") {
		t.Fatalf("diff lacks the counter field: %s", diff)
	}
}

func TestEpochReuseRejected(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	if err := b.NewEpoch("book-binance-2"); err != nil {
		t.Fatalf("NewEpoch: %v", err)
	}
	// Re-entering the retired initial generation must fail: a delayed
	// delivery from it can never become current again.
	if err := b.NewEpoch("book-a-1"); err == nil {
		t.Fatal("a retired epoch id was reused")
	}
}

func TestStaleInterruptIgnored(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 101, 1100, nil, nil), 1110)
	if err := b.NewEpoch("book-binance-2"); err != nil {
		t.Fatalf("NewEpoch: %v", err)
	}
	mustApplySnapshot(t, b, labeledSnapshot("book-binance-2", 200, 1200, levels(lvl("91", "1")), levels(lvl("101", "1"))), 1210)
	mustApplyDelta(t, b, labeledDelta("book-binance-2", 201, 201, 1250, nil, nil), 1255)
	if ready, _ := b.Readiness(1260); !ready {
		t.Fatal("replacement generation is not ready")
	}
	if err := b.Interrupt("book-binance-1", ""); err != nil {
		t.Fatalf("stale interrupt: %v", err)
	}
	if ready, reason := b.Readiness(1270); !ready || reason != "" {
		t.Fatalf("stale disconnect invalidated the replacement: %v %q", ready, reason)
	}
	if err := b.Interrupt("book-binance-2", "gap"); err != nil {
		t.Fatalf("current interrupt: %v", err)
	}
	if err := b.Interrupt("", ""); err == nil {
		t.Fatal("an unlabeled interrupt after a switch was accepted")
	}
	if ready, reason := b.Readiness(1280); ready || reason != ReasonInvalidBook {
		t.Fatalf("current disconnect ignored: %v %q", ready, reason)
	}
}

func TestForeignGarbageDeltaDropped(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 1000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 1010)
	mustApplyDelta(t, b, delta(101, 101, 1100, nil, nil), 1110)
	// A revoked-generation delivery is discarded before validation: its
	// malformed payload must not abort the stream.
	foreign := Delta{Epoch: "book-binance-9", StartSeq: 102, EndSeq: 102, EventTimeMS: 9999, Bids: []Level{{Price: "007", Quantity: "1"}}}
	if err := b.ApplyDelta(foreign, 1120); err != nil {
		t.Fatalf("foreign garbage aborted replay: %v", err)
	}
	if ready, _ := b.Readiness(1130); !ready {
		t.Fatal("foreign garbage disturbed the current book")
	}
}

func TestCaseSizeCapRejectsExcess(t *testing.T) {
	dir := t.TempDir()
	valid := "{\"name\":\"cap\",\"config\":{\"venue\":\"x\",\"instrument\":\"BTC/USDT\",\"max_age_ms\":500,\"buffer_limit\":8,\"epoch\":\"e\",\"catalog_version\":1,\"mode\":\"synthetic\",\"base_asset_id\":\"b\",\"quote_asset_id\":\"q\"},\"events\":\"events.ndjson\",\"checkpoints\":[{\"afterEvent\":1,\"nowMs\":1,\"expectReady\":false,\"expectReason\":\"syncing\"}]}"
	padded := valid + strings.Repeat(" ", 1<<20)
	if err := os.WriteFile(filepath.Join(dir, "case.json"), []byte(padded), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := LoadCase(filepath.Join(dir, "case.json")); err == nil || !strings.Contains(err.Error(), "byte cap") {
		t.Fatalf("oversized case accepted: %v", err)
	}
}
func TestMixedReplayRejectsUnlabeledBridge(t *testing.T) {
	// Once a journal has used more than one generation, an unlabeled
	// delivery has no provable owner: replay must reject it loudly instead
	// of letting it bridge the current book.
	cfg := testConfig()
	events := []Event{
		{Kind: KindSnapshot, Epoch: "book-a-1", LastUpdateID: 100, E: 1000,
			Bids: [][]string{{"90", "2"}}, Asks: [][]string{{"100", "1"}}, ReceivedAtMS: 1010},
		{Kind: KindEpoch, Reason: "book-a-2", ReceivedAtMS: 1100},
		{Kind: KindDelta, U: 201, UEnd: 201, E: 1200,
			B: [][]string{{"94", "1"}}, A: [][]string{}, ReceivedAtMS: 1210},
		{Kind: KindSnapshot, Epoch: "book-a-2", LastUpdateID: 200, E: 1300,
			Bids: [][]string{{"91", "3"}}, Asks: [][]string{{"101", "2"}}, ReceivedAtMS: 1310},
	}
	c := Case{Name: "mixed-unlabeled", Config: cfg,
		Checkpoints: []Checkpoint{{AfterEvent: 4, NowMS: 1320, ExpectReady: true}}}
	_, err := Run(c, events)
	if err == nil || !strings.Contains(err.Error(), "unlabeled") {
		t.Fatalf("unlabeled bridge accepted: %v", err)
	}
}
func TestFutureDecisionRejected(t *testing.T) {
	b := New(testConfig())
	mustApplySnapshot(t, b, snapshot(100, 10000, levels(lvl("90", "2")), levels(lvl("100", "1"))), 10010)
	mustApplyDelta(t, b, delta(101, 101, 10100, levels(lvl("91", "1")), nil), 10110)
	// A decision time before the data existed must fail closed: the book
	// cannot be eligible before its own exchange clock.
	if ready, reason := b.Readiness(10000); ready || reason != ReasonFutureClock {
		t.Fatalf("future decision accepted: %v %q", ready, reason)
	}
	if ready, reason := b.Readiness(10100); !ready || reason != "" {
		t.Fatalf("data is not eligible at its own time: %v %q", ready, reason)
	}
}

func TestRunRejectsCheckpointBeforeEvents(t *testing.T) {
	cfg := testConfig()
	events := []Event{
		{Kind: KindSnapshot, Epoch: "book-a-1", LastUpdateID: 100, E: 10000,
			Bids: [][]string{{"90", "2"}}, Asks: [][]string{{"100", "1"}}, ReceivedAtMS: 10010},
		{Kind: KindDelta, Epoch: "book-a-1", U: 101, UEnd: 101, E: 10100,
			B: [][]string{{"91", "1"}}, A: [][]string{}, ReceivedAtMS: 10110},
	}
	c := Case{Name: "early-checkpoint", Config: cfg,
		Checkpoints: []Checkpoint{{AfterEvent: 2, NowMS: 10000, ExpectReady: true}}}
	_, err := Run(c, events)
	if err == nil || !strings.Contains(err.Error(), "before the applied events were captured") {
		t.Fatalf("early checkpoint accepted: %v", err)
	}
}

func TestConfigValidationRejectsInvalidStreams(t *testing.T) {
	valid := testConfig()
	for name, mutate := range map[string]func(*Config){
		"catalog-version-zero": func(c *Config) { c.CatalogVersion = 0 },
		"empty-venue":          func(c *Config) { c.Venue = "" },
		"unknown-mode":         func(c *Config) { c.Mode = "backtest" },
		"zero-max-age":         func(c *Config) { c.MaxAgeMS = 0 },
		"zero-buffer-limit":    func(c *Config) { c.BufferLimit = 0 },
		"empty-epoch":          func(c *Config) { c.Epoch = "" },
	} {
		cfg := valid
		mutate(&cfg)
		c := Case{Name: name, Config: cfg}
		if err := validateConfig(c); err == nil {
			t.Fatalf("%s: invalid configuration accepted", name)
		}
	}
	if err := validateConfig(Case{Name: "valid", Config: valid}); err != nil {
		t.Fatalf("valid configuration rejected: %v", err)
	}
}
func TestConfigValidationBoundsThroughLoadCase(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig()
	if err := os.WriteFile(filepath.Join(dir, "events.ndjson"),
		[]byte("{\"kind\":\"snapshot\",\"epoch\":\"book-a-1\",\"lastUpdateId\":100,\"E\":1000,\"bids\":[[\"90\",\"2\"]],\"asks\":[[\"100\",\"1\"]],\"receivedAtMs\":1010}\n"), 0o644); err != nil {
		t.Fatalf("write events: %v", err)
	}
	write := func(catalog int64) string {
		c := Case{Name: "bounds", Config: cfg, Events: "events.ndjson",
			Checkpoints: []Checkpoint{{AfterEvent: 1, NowMS: 2000, ExpectReady: false, ExpectReason: ReasonSyncing}}}
		c.Config.CatalogVersion = catalog
		p := filepath.Join(dir, fmt.Sprintf("case-%d.json", catalog))
		raw, _ := json.Marshal(c)
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		return p
	}
	// The maximum contract revision loads; one above it is rejected.
	if _, _, err := LoadCase(write(maxCounter)); err != nil {
		t.Fatalf("maximum catalog revision rejected: %v", err)
	}
	if _, _, err := LoadCase(write(maxCounter + 1)); err == nil || !strings.Contains(err.Error(), "counter range") {
		t.Fatalf("catalog revision above the counter range accepted: %v", err)
	}
}
