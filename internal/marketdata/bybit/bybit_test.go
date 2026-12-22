package bybit

import (
	"strings"
	"testing"

	"github.com/mioxin/arb-info/internal/book"
)

func testConfig() Config {
	return Config{
		Mode:           "synthetic",
		Venue:          "bybit",
		Symbol:         "BTCUSDT",
		Instrument:     "BTC/USDT",
		BaseAssetID:    "synthetic:BTC",
		QuoteAssetID:   "synthetic:USDT",
		CatalogVersion: 1,
		Epoch:          "bybit-book-1",
		MaxAgeMS:       500,
	}
}

func snapFrame(bids, asks [][]string, cts int64) Frame {
	return Frame{
		Topic: "orderbook.50.BTCUSDT",
		Type:  KindSnapshot,
		TS:    cts + 1,
		CTS:   cts,
		Data:  FrameData{Symbol: "BTCUSDT", U: 1, Seq: 1, B: bids, A: asks},
	}
}

func deltaFrame(bids, asks [][]string, cts int64) Frame {
	return Frame{
		Topic: "orderbook.50.BTCUSDT",
		Type:  KindDelta,
		TS:    cts + 1,
		CTS:   cts,
		Data:  FrameData{Symbol: "BTCUSDT", U: 2, Seq: 2, B: bids, A: asks},
	}
}

func TestSnapshotReplacesAndIsReady(t *testing.T) {
	b := New(testConfig())
	err := b.ApplySnapshot(snapFrame(
		[][]string{{"102", "2"}, {"101", "1"}},
		[][]string{{"100", "1"}, {"103", "3"}},
		1000,
	), 1010)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	st := b.State()
	if st.Quality != book.QualityReady {
		t.Fatalf("quality %q want ready (reason %q)", st.Quality, st.Reason)
	}
	if len(st.Bids) != 2 || st.Bids[0].Price != "102" || st.Bids[1].Price != "101" {
		t.Fatalf("bids must descend: %+v", st.Bids)
	}
	if len(st.Asks) != 2 || st.Asks[0].Price != "100" || st.Asks[1].Price != "103" {
		t.Fatalf("asks must ascend: %+v", st.Asks)
	}
	if st.BookVersion != 1 {
		t.Fatalf("book_version %d want 1", st.BookVersion)
	}
	if st.SourceSequence["u"] != "1" || st.SourceSequence["seq"] != "1" {
		t.Fatalf("source_sequence %v", st.SourceSequence)
	}
	if st.SourceTimeMS == nil || *st.SourceTimeMS != 1000 {
		t.Fatalf("source_time_ms %v want 1000", st.SourceTimeMS)
	}
	if ok, reason := b.Readiness(1000 + 500); !ok {
		t.Fatalf("fresh through lastEvent+maxAge inclusive, got %q", reason)
	}
	if ok, _ := b.Readiness(1000 + 501); ok {
		t.Fatal("must be stale one millisecond past the boundary")
	}
}

func TestSecondSnapshotReplacesBothSides(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	if err := b.ApplySnapshot(snapFrame([][]string{{"99", "5"}}, [][]string{{"105", "5"}}, 1100), 1110); err != nil {
		t.Fatalf("second snapshot: %v", err)
	}
	st := b.State()
	if st.Bids[0].Price != "99" || st.Asks[0].Price != "105" {
		t.Fatalf("second snapshot must replace both sides: %+v %+v", st.Bids, st.Asks)
	}
	if st.BookVersion != 2 {
		t.Fatalf("book_version %d want 2", st.BookVersion)
	}
}

func TestDuplicateSnapshotDoesNotAdvanceBookVersion(t *testing.T) {
	b := New(testConfig())
	frame := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
	if err := b.ApplySnapshot(frame, 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	before := b.State()
	if err := b.ApplySnapshot(frame, 1110); err != nil {
		t.Fatalf("duplicate snapshot: %v", err)
	}
	after := b.State()
	if after.BookVersion != before.BookVersion || *after.SourceTimeMS != *before.SourceTimeMS {
		t.Fatalf("duplicate snapshot changed state: before=%+v after=%+v", before, after)
	}
}

func TestDelayedDuplicateSnapshotDoesNotRollBackReplacement(t *testing.T) {
	b := New(testConfig())
	first := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
	replacement := snapFrame([][]string{{"102", "1"}}, [][]string{{"99", "1"}}, 1100)
	if err := b.ApplySnapshot(first, 1010); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	if err := b.ApplySnapshot(replacement, 1110); err != nil {
		t.Fatalf("replacement snapshot: %v", err)
	}
	if err := b.ApplySnapshot(first, 1120); err != nil {
		t.Fatalf("delayed duplicate snapshot: %v", err)
	}
	st := b.State()
	if st.BookVersion != 2 || st.Bids[0].Price != "102" || *st.SourceTimeMS != 1100 {
		t.Fatalf("delayed duplicate rolled back state: %+v", st)
	}
}

func TestCaptureLossRejectsOldSnapshotUntilFreshSourceTime(t *testing.T) {
	b := New(testConfig())
	old := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1020)
	if err := b.ApplySnapshot(old, 1030); err != nil {
		t.Fatalf("old snapshot: %v", err)
	}
	if err := b.Interrupt("capture_loss", 1050); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if err := b.ApplySnapshot(old, 1060); err != nil {
		t.Fatalf("replayed old snapshot: %v", err)
	}
	if b.State().Quality != book.QualityInvalid {
		t.Fatal("old snapshot after capture loss must not recover the book")
	}
	fresh := old
	fresh.CTS, fresh.TS = 1100, 1101
	if err := b.ApplySnapshot(fresh, 1110); err != nil {
		t.Fatalf("fresh snapshot: %v", err)
	}
	if b.State().Quality != book.QualityReady {
		t.Fatal("fresh snapshot must recover the book")
	}
	late := fresh
	late.CTS, late.TS = 1045, 1046
	late.Data.U, late.Data.Seq = 5, 5
	if err := b.ApplySnapshot(late, 1115); err != nil {
		t.Fatalf("late pre-interrupt snapshot: %v", err)
	}
	if b.State().SourceTimeMS == nil || *b.State().SourceTimeMS != 1100 {
		t.Fatal("late pre-interrupt snapshot must not replace recovered source time")
	}
	for _, cts := range []int64{1050, 1060} {
		late.CTS, late.TS = cts, cts+1
		if err := b.ApplySnapshot(late, 1120); err != nil {
			t.Fatalf("late snapshot at %d: %v", cts, err)
		}
	}
	if err := b.ApplySnapshot(old, 1120); err != nil {
		t.Fatalf("late replayed snapshot: %v", err)
	}
	st := b.State()
	if st.BookVersion != 3 || st.SourceTimeMS == nil || *st.SourceTimeMS != 1100 {
		t.Fatalf("late replayed snapshot must not roll back recovered state: cts=%d last=%d state=%+v history=%+v", old.CTS, b.core.LastEventMS(), st, b.snapshotHistory)
	}
}

func TestNewEpochClearsPriorInvalidationThreshold(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("initial snapshot: %v", err)
	}
	if err := b.Interrupt("capture_loss", 1050); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if err := b.NewEpoch("bybit-book-2", 1055); err != nil {
		t.Fatalf("epoch: %v", err)
	}
	fresh := snapFrame([][]string{{"101", "2"}}, [][]string{{"100", "2"}}, 1045)
	if err := b.ApplySnapshot(fresh, 1060); err != nil {
		t.Fatalf("new epoch snapshot: %v", err)
	}
	if b.State().Quality != book.QualityReady {
		t.Fatal("new epoch snapshot must not inherit old invalidation threshold")
	}
}

func TestSnapshotWithNewSequenceAtSameSourceTimeIsAccepted(t *testing.T) {
	b := New(testConfig())
	first := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1030)
	if err := b.ApplySnapshot(first, 1040); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	next := first
	next.Data.U, next.Data.Seq = 3, 3
	next.Data.B = [][]string{{"99", "1"}}
	if err := b.ApplySnapshot(next, 1045); err != nil {
		t.Fatalf("same-time newer snapshot: %v", err)
	}
	st := b.State()
	if st.Bids[0].Price != "99" || st.BookVersion != 2 {
		t.Fatalf("same-time newer snapshot was dropped: %+v", st)
	}
}

func TestSnapshotWithSequenceRollbackIsIgnored(t *testing.T) {
	b := New(testConfig())
	first := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1030)
	first.Data.U, first.Data.Seq = 2, 2
	if err := b.ApplySnapshot(first, 1040); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	rollback := first
	rollback.CTS, rollback.TS = 1040, 1041
	rollback.Data.U, rollback.Data.Seq = 3, 1
	rollback.Data.B = [][]string{{"99", "1"}}
	if err := b.ApplySnapshot(rollback, 1045); err != nil {
		t.Fatalf("rollback snapshot: %v", err)
	}
	st := b.State()
	if st.Bids[0].Price != "101" || st.BookVersion != 1 {
		t.Fatalf("sequence rollback was accepted: %+v", st)
	}
}

func TestRestartSnapshotMayResetUWhenSeqAdvances(t *testing.T) {
	b := New(testConfig())
	first := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1040)
	first.Data.U, first.Data.Seq = 3, 3
	if err := b.ApplySnapshot(first, 1050); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	restart := first
	restart.CTS, restart.TS = 1100, 1101
	restart.Data.U, restart.Data.Seq = 1, 4
	restart.Data.B = [][]string{{"99", "1"}}
	if err := b.ApplySnapshot(restart, 1110); err != nil {
		t.Fatalf("restart snapshot: %v", err)
	}
	if st := b.State(); st.Bids[0].Price != "99" || st.BookVersion != 2 {
		t.Fatalf("restart snapshot was rejected: %+v", st)
	}
}

func TestPreRestartDeltaCannotRollBackRestartedBook(t *testing.T) {
	b := New(testConfig())
	restarted := snapFrame([][]string{{"99", "1"}}, [][]string{{"100", "1"}}, 1100)
	restarted.Data.U, restarted.Data.Seq = 1, 4
	if err := b.ApplySnapshot(restarted, 1110); err != nil {
		t.Fatalf("restart snapshot: %v", err)
	}
	old := deltaFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1040)
	old.Data.U, old.Data.Seq = 30, 3
	if err := b.ApplyDelta(old, 1120); err != nil {
		t.Fatalf("old delta: %v", err)
	}
	st := b.State()
	if st.Bids[0].Price != "99" || st.BookVersion != 1 || *st.SourceTimeMS != 1100 {
		t.Fatalf("pre-restart delta was accepted: %+v", st)
	}
}

func TestSnapshotSourceTimeCannotRollBackWithNewerSequence(t *testing.T) {
	b := New(testConfig())
	first := snapFrame([][]string{{"99", "1"}}, [][]string{{"100", "1"}}, 1100)
	first.Data.U, first.Data.Seq = 1, 4
	if err := b.ApplySnapshot(first, 1110); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	older := first
	older.CTS, older.TS = 1060, 1061
	older.Data.U, older.Data.Seq = 2, 5
	older.Data.B = [][]string{{"101", "1"}}
	if err := b.ApplySnapshot(older, 1120); err != nil {
		t.Fatalf("older snapshot: %v", err)
	}
	st := b.State()
	if st.Bids[0].Price != "99" || st.BookVersion != 1 || *st.SourceTimeMS != 1100 {
		t.Fatalf("source-time rollback was accepted: %+v", st)
	}
}

func TestCaptureLossRejectsSequenceRollbackDuringRecovery(t *testing.T) {
	b := New(testConfig())
	first := snapFrame([][]string{{"99", "1"}}, [][]string{{"100", "1"}}, 1040)
	first.Data.U, first.Data.Seq = 3, 3
	if err := b.ApplySnapshot(first, 1050); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}
	if err := b.Interrupt("capture_loss", 1055); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	recovery := first
	recovery.CTS, recovery.TS = 1100, 1101
	recovery.Data.U, recovery.Data.Seq = 1, 2
	if err := b.ApplySnapshot(recovery, 1110); err != nil {
		t.Fatalf("rollback recovery snapshot: %v", err)
	}
	if b.State().Quality != book.QualityInvalid {
		t.Fatal("same-epoch sequence rollback must not recover the book")
	}
}

func TestDeltaAbsoluteSizeAndZeroDelete(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame(
		[][]string{{"102", "2"}, {"101", "1"}},
		[][]string{{"100", "1"}},
		1000,
	), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	err := b.ApplyDelta(deltaFrame(
		[][]string{{"102", "9"}, {"101", "0"}, {"104", "4"}},
		[][]string{{"100", "0"}, {"98", "7"}},
		1050,
	), 1060)
	if err != nil {
		t.Fatalf("delta: %v", err)
	}
	st := b.State()
	bidPrices := map[string]bool{}
	for _, l := range st.Bids {
		bidPrices[l.Price] = true
	}
	if !bidPrices["102"] || bidPrices["101"] || !bidPrices["104"] {
		t.Fatalf("bids after delta: %+v", st.Bids)
	}
	if b.State().Bids[0].Price != "104" || len(st.Bids) != 2 {
		t.Fatalf("bids must be 104 then 102: %+v", st.Bids)
	}
	if len(st.Asks) != 1 || st.Asks[0].Price != "98" || st.Asks[0].Quantity != "7" {
		t.Fatalf("asks after delta: %+v", st.Asks)
	}
	if st.SourceSequence["u"] != "2" || st.SourceSequence["seq"] != "2" {
		t.Fatalf("sequence after delta: %v", st.SourceSequence)
	}
	if st.BookVersion != 2 {
		t.Fatalf("book_version %d want 2", st.BookVersion)
	}
}

func TestDuplicateAndOlderDeltasDoNotChangeState(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := b.ApplyDelta(deltaFrame([][]string{{"101", "2"}}, [][]string{{"100", "2"}}, 1050), 1060); err != nil {
		t.Fatalf("delta: %v", err)
	}
	before := b.State()
	duplicate := deltaFrame([][]string{{"101", "9"}}, [][]string{{"100", "9"}}, 1200)
	if err := b.ApplyDelta(duplicate, 1210); err != nil {
		t.Fatalf("duplicate delta: %v", err)
	}
	older := duplicate
	older.Data.U, older.Data.Seq, older.CTS, older.TS = 1, 1, 1300, 1301
	if err := b.ApplyDelta(older, 1310); err != nil {
		t.Fatalf("older delta: %v", err)
	}
	after := b.State()
	if after.BookVersion != before.BookVersion || after.Bids[0].Quantity != before.Bids[0].Quantity ||
		after.Asks[0].Quantity != before.Asks[0].Quantity || *after.SourceTimeMS != *before.SourceTimeMS {
		t.Fatalf("duplicate or older delta changed state: before=%+v after=%+v", before, after)
	}
}

func TestInterruptInvalidatesUntilSnapshot(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := b.Interrupt("disconnect", 1200); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	st := b.State()
	if st.Quality != book.QualityInvalid || st.Reason != "disconnect" {
		t.Fatalf("quality %q reason %q", st.Quality, st.Reason)
	}
	if len(st.Bids) != 0 || len(st.Asks) != 0 {
		t.Fatalf("invalid state must carry empty sides: %+v %+v", st.Bids, st.Asks)
	}
	// Deltas in the invalid window are dropped by contract.
	if err := b.ApplyDelta(deltaFrame([][]string{{"101", "5"}}, [][]string{{"100", "5"}}, 1250), 1260); err != nil {
		t.Fatalf("delta during invalid: %v", err)
	}
	if b.State().Quality != book.QualityInvalid {
		t.Fatal("delta during invalid must not recover the book")
	}
	// A new snapshot replaces the base and recovers.
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "5"}}, [][]string{{"100", "5"}}, 1300), 1310); err != nil {
		t.Fatalf("recovery snapshot: %v", err)
	}
	st = b.State()
	if st.Quality != book.QualityReady || st.Bids[0].Quantity != "5" {
		t.Fatalf("recovered state: %+v", st.Bids)
	}
}

func TestDeltaBeforeAnySnapshotIsDropped(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplyDelta(deltaFrame([][]string{{"101", "5"}}, [][]string{{"100", "5"}}, 1000), 1010); err != nil {
		t.Fatalf("delta: %v", err)
	}
	st := b.State()
	if st.Quality != book.QualityInvalid || st.Reason != book.ReasonSyncing {
		t.Fatalf("pre-snapshot delta must leave the book syncing: %q %q", st.Quality, st.Reason)
	}
	if st.BookVersion != 0 {
		t.Fatalf("dropped delta must not bump book_version, got %d", st.BookVersion)
	}
}

func TestRejectedCurrentDeltaInvalidatesUntilSnapshot(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	rejected := deltaFrame([][]string{{"102"}}, nil, 1050)
	if err := b.ApplyDelta(rejected, 1060); err == nil {
		t.Fatal("malformed current delta must be rejected")
	}
	if ready, _ := b.Readiness(1060); ready {
		t.Fatal("rejected current delta must invalidate the book")
	}
	valid := deltaFrame([][]string{{"103", "2"}}, nil, 1070)
	if err := b.ApplyDelta(valid, 1080); err != nil {
		t.Fatalf("valid delta after rejection: %v", err)
	}
	if ready, reason := b.Readiness(1080); ready || reason != book.ReasonInvalidBook {
		t.Fatalf("valid delta must not recover rejected base: ready=%v reason=%q", ready, reason)
	}
	recovery := snapFrame([][]string{{"103", "2"}}, [][]string{{"100", "1"}}, 1090)
	if err := b.ApplySnapshot(recovery, 1100); err != nil {
		t.Fatalf("recovery snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1100); !ready || reason != "" {
		t.Fatalf("recovery snapshot must restore readiness: ready=%v reason=%q", ready, reason)
	}
}

func TestDelayedInterruptCannotMoveRecoveryCutoffBackward(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := b.Interrupt("capture_loss", 1100); err != nil {
		t.Fatalf("first interrupt: %v", err)
	}
	if err := b.Interrupt("disconnect", 1050); err != nil {
		t.Fatalf("delayed interrupt: %v", err)
	}
	late := snapFrame([][]string{{"102", "2"}}, [][]string{{"99", "2"}}, 1070)
	if err := b.ApplySnapshot(late, 1110); err != nil {
		t.Fatalf("late snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1110); ready || reason == "" {
		t.Fatalf("late snapshot must not clear newest recovery cutoff: ready=%v reason=%q", ready, reason)
	}
	fresh := snapFrame([][]string{{"102", "2"}}, [][]string{{"99", "2"}}, 1110)
	if err := b.ApplySnapshot(fresh, 1120); err != nil {
		t.Fatalf("fresh snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1120); !ready || reason != "" {
		t.Fatalf("fresh snapshot must recover: ready=%v reason=%q", ready, reason)
	}
}

func TestMalformedDelayedDeltaCannotMoveRecoveryCutoffBackward(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := b.Interrupt("capture_loss", 1100); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	malformed := deltaFrame([][]string{{"102"}}, nil, 1050)
	if err := b.ApplyDelta(malformed, 1050); err == nil {
		t.Fatal("malformed delayed delta must be rejected")
	}
	late := snapFrame([][]string{{"102", "2"}}, [][]string{{"99", "2"}}, 1070)
	if err := b.ApplySnapshot(late, 1110); err != nil {
		t.Fatalf("late snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1110); ready || reason == "" {
		t.Fatalf("late snapshot must not clear newest recovery cutoff: ready=%v reason=%q", ready, reason)
	}
	fresh := snapFrame([][]string{{"102", "2"}}, [][]string{{"99", "2"}}, 1110)
	if err := b.ApplySnapshot(fresh, 1120); err != nil {
		t.Fatalf("fresh snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1120); !ready || reason != "" {
		t.Fatalf("fresh snapshot must recover: ready=%v reason=%q", ready, reason)
	}
}

func TestRejectedDeltaWithInvalidTimestampInvalidatesReadyBook(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	delta := deltaFrame([][]string{{"102", "2"}}, nil, 1050)
	if err := b.ApplyDelta(delta, -1); err == nil {
		t.Fatal("delta with invalid capture timestamp must be rejected")
	}
	if ready, reason := b.Readiness(1010); ready || reason != book.ReasonInvalidBook {
		t.Fatalf("invalid timestamp must invalidate ready book: ready=%v reason=%q", ready, reason)
	}
	if got := b.State().ReceivedAtMS; got != 1010 {
		t.Fatalf("invalid timestamp must preserve trusted receipt: got %d", got)
	}
	replay := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
	if err := b.ApplySnapshot(replay, 1020); err != nil {
		t.Fatalf("replayed snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1020); ready || reason == "" {
		t.Fatalf("replayed snapshot must not recover: ready=%v reason=%q", ready, reason)
	}
	fresh := snapFrame([][]string{{"102", "2"}}, [][]string{{"99", "2"}}, 1010)
	if err := b.ApplySnapshot(fresh, 1030); err != nil {
		t.Fatalf("fresh snapshot: %v", err)
	}
	if ready, reason := b.Readiness(1030); !ready || reason != "" {
		t.Fatalf("fresh snapshot must recover: ready=%v reason=%q", ready, reason)
	}
}

func TestNewEpochRetiresOldState(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := b.NewEpoch("bybit-book-2", 1100); err != nil {
		t.Fatalf("new epoch: %v", err)
	}
	st := b.State()
	if st.Epoch != "bybit-book-2" || st.Quality != book.QualityInvalid || len(st.Bids) != 0 {
		t.Fatalf("epoch switch must invalidate: %+v", st)
	}
	if err := b.NewEpoch("bybit-book-2", 1200); err == nil {
		t.Fatal("re-entering the same epoch must fail")
	}
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1300), 1310); err != nil {
		t.Fatalf("snapshot in new epoch: %v", err)
	}
	if b.State().Quality != book.QualityReady {
		t.Fatal("snapshot in the new epoch must recover")
	}
}

func TestRetiredEpochDeltaDoesNotInvalidateReplacement(t *testing.T) {
	b := New(testConfig())
	if err := b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000), 1010); err != nil {
		t.Fatalf("initial snapshot: %v", err)
	}
	if err := b.NewEpoch("bybit-book-2", 1100); err != nil {
		t.Fatalf("new epoch: %v", err)
	}
	if err := b.ApplySnapshot(snapFrame([][]string{{"102", "2"}}, [][]string{{"99", "2"}}, 1110), 1120); err != nil {
		t.Fatalf("replacement snapshot: %v", err)
	}
	old := deltaFrame([][]string{{"101", "9"}}, nil, 1130)
	old.Type = KindDelta
	if err := b.Apply(Event{Kind: KindDelta, Epoch: "bybit-book-1", Frame: old, ReceivedAtMS: 1140}); err != nil {
		t.Fatalf("retired epoch delta: %v", err)
	}
	if ready, reason := b.Readiness(1140); !ready || reason != "" {
		t.Fatalf("retired epoch delta changed replacement readiness: ready=%v reason=%q", ready, reason)
	}
	if got := b.State().Bids[0].Price; got != "102" {
		t.Fatalf("retired epoch delta changed replacement book: %s", got)
	}
}

func TestFrameValidationRejectsMalformedInput(t *testing.T) {
	cfg := testConfig()
	cases := []struct {
		name string
		run  func(*Book) error
		want string
	}{
		{"wrong topic", func(b *Book) error {
			f := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
			f.Topic = "orderbook.50.ETHUSDT"
			return b.ApplySnapshot(f, 1010)
		}, "does not match symbol"},
		{"wrong payload symbol", func(b *Book) error {
			f := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
			f.Data.Symbol = "ETHUSDT"
			return b.ApplySnapshot(f, 1010)
		}, "payload symbol"},
		{"future event time", func(b *Book) error {
			return b.ApplySnapshot(snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 3000), 1010)
		}, "in the future"},
		{"missing cts", func(b *Book) error {
			f := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
			f.CTS = 0
			return b.ApplySnapshot(f, 1010)
		}, "cts is missing"},
		{"missing native sequence", func(b *Book) error {
			f := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
			f.Data.U = 0
			return b.ApplySnapshot(f, 1010)
		}, "native sequence is missing"},
		{"zero snapshot quantity", func(b *Book) error {
			return b.ApplySnapshot(snapFrame([][]string{{"101", "0"}}, [][]string{{"100", "1"}}, 1000), 1010)
		}, "must be positive"},
		{"malformed decimal", func(b *Book) error {
			return b.ApplySnapshot(snapFrame([][]string{{"10e1", "1"}}, [][]string{{"100", "1"}}, 1000), 1010)
		}, "malformed"},
		{"bad pair arity", func(b *Book) error {
			f := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
			f.Data.B = [][]string{{"101"}}
			return b.ApplySnapshot(f, 1010)
		}, "malformed"},
		{"one-sided snapshot", func(b *Book) error {
			f := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000)
			f.Data.A = nil
			return b.ApplySnapshot(f, 1010)
		}, "both sides"},
		{"counter range", func(b *Book) error {
			return b.Interrupt("x", -1)
		}, "counter range"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := New(cfg)
			err := c.run(b)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestLoadEventsReplaysWireLines(t *testing.T) {
	const fullNDJSON = `{"topic":"orderbook.50.BTCUSDT","type":"snapshot","ts":1001,"cts":1000,"data":{"s":"BTCUSDT","u":1,"seq":1,"b":[["101","1"]],"a":[["100","1"]]},"receivedAtMs":1010}
{"topic":"orderbook.50.BTCUSDT","type":"delta","ts":1051,"cts":1050,"data":{"s":"BTCUSDT","u":2,"seq":2,"b":[["101","9"]],"a":[["100","0"]]},"receivedAtMs":1060}
{"kind":"interrupt","reason":"disconnect","receivedAtMs":1200}
`
	const epochNDJSON = `{"kind":"epoch","epoch":"bybit-book-2","receivedAtMs":1250}
`
	ev, err := readEvents(strings.NewReader(fullNDJSON + epochNDJSON))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(ev) != 4 {
		t.Fatalf("events %d want 4", len(ev))
	}
	b := New(testConfig())
	for _, e := range ev {
		if err := b.Apply(e); err != nil {
			t.Fatalf("apply %s: %v", e.Kind, err)
		}
	}
	st := b.State()
	if st.Quality != book.QualityInvalid || st.Reason != book.ReasonSyncing {
		t.Fatalf("after epoch switch: %q %q", st.Quality, st.Reason)
	}
	// Without the epoch line the interrupt reason stays visible.
	ev2, err := readEvents(strings.NewReader(fullNDJSON))
	if err != nil {
		t.Fatalf("load 2: %v", err)
	}
	b2 := New(testConfig())
	for _, e := range ev2 {
		if err := b2.Apply(e); err != nil {
			t.Fatalf("apply 2 %s: %v", e.Kind, err)
		}
	}
	st2 := b2.State()
	if st2.Quality != book.QualityInvalid || st2.Reason != "disconnect" {
		t.Fatalf("interrupt must hold: %q %q", st2.Quality, st2.Reason)
	}
}

func TestApplyRejectsUnownedAndRetiredEpochEvents(t *testing.T) {
	b := New(testConfig())
	if err := b.Apply(Event{
		Kind:         KindSnapshot,
		Epoch:        "bybit-book-1",
		Frame:        snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1000),
		ReceivedAtMS: 1010,
	}); err != nil {
		t.Fatalf("initial snapshot: %v", err)
	}
	if err := b.Apply(Event{Kind: KindEpoch, Epoch: "bybit-book-2", ReceivedAtMS: 1100}); err != nil {
		t.Fatalf("epoch switch: %v", err)
	}
	frame := snapFrame([][]string{{"101", "1"}}, [][]string{{"100", "1"}}, 1200)
	if err := b.Apply(Event{Kind: KindSnapshot, Frame: frame, ReceivedAtMS: 1210}); err == nil {
		t.Fatal("unlabeled snapshot after epoch switch must be rejected")
	}
	if err := b.Apply(Event{Kind: KindInterrupt, Reason: "disconnect", ReceivedAtMS: 1220}); err == nil {
		t.Fatal("unlabeled interrupt after epoch switch must be rejected")
	}
	if err := b.Apply(Event{Kind: KindSnapshot, Epoch: "bybit-book-1", Frame: frame, ReceivedAtMS: 1210}); err == nil {
		t.Fatal("retired epoch snapshot must be rejected")
	}
	frame.CTS = 1300
	frame.TS = 1301
	if err := b.Apply(Event{Kind: KindSnapshot, Epoch: "bybit-book-2", Frame: frame, ReceivedAtMS: 1310}); err != nil {
		t.Fatalf("current epoch snapshot: %v", err)
	}
	if err := b.Apply(Event{Kind: KindEpoch, Epoch: "bybit-book-1", ReceivedAtMS: 1400}); err == nil {
		t.Fatal("retired epoch must not be reusable")
	}
}

func TestLoadEventsRejectsBadShapes(t *testing.T) {
	cases := []struct {
		name, ndjson, want string
	}{
		{"missing received", `{"topic":"orderbook.50.BTCUSDT","type":"snapshot","ts":1,"cts":1,"data":{"s":"BTCUSDT","u":1,"seq":1,"b":[["1","1"]],"a":[["1","1"]]}}`, "receivedAtMs is required"},
		{"unknown kind", `{"kind":"pause","receivedAtMs":1}`, "unknown kind"},
		{"epoch without id", `{"kind":"epoch","receivedAtMs":1}`, "epoch id is required"},
		{"unknown frame type", `{"topic":"orderbook.50.BTCUSDT","type":"patch","ts":1,"cts":1,"data":{"s":"BTCUSDT","u":1,"seq":1,"b":[["1","1"]],"a":[["1","1"]]},"receivedAtMs":2}`, "unknown frame type"},
		{"frame without data", `{"topic":"orderbook.50.BTCUSDT","type":"snapshot","ts":1,"receivedAtMs":2}`, "frame requires"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := readEvents(strings.NewReader(c.ndjson))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestRepeatedPriceAndDelayedCapture(t *testing.T) {
	b := New(testConfig())
	snapshot := snapFrame([][]string{{"100", "2"}, {"100.00", "3"}}, [][]string{{"101", "1"}}, 1000)
	if err := b.ApplySnapshot(snapshot, 1100); err != nil {
		t.Fatal(err)
	}
	if got := b.State().Bids; len(got) != 1 || got[0] != (book.Level{Price: "100.00", Quantity: "3"}) {
		t.Fatalf("snapshot duplicate: %+v", got)
	}
	delta := deltaFrame([][]string{{"100.0", "0"}, {"100", "4"}}, nil, 1001)
	delta.Data.Seq = 2
	if err := b.ApplyDelta(delta, 1002); err != nil {
		t.Fatal(err)
	}
	got := b.State()
	if got.ReceivedAtMS != 1002 || len(got.Bids) != 1 || got.Bids[0] != (book.Level{Price: "100", Quantity: "4"}) {
		t.Fatalf("ordered updates and capture time: %+v", got)
	}
}

// TestCheckpointKeepsBybitExceptions pins the rules that differ from l2's
// defaults: using the default instead would silently change checkpoint bytes.
// Every case starts from a live book captured at 1100, at version 1.
func TestCheckpointKeepsBybitExceptions(t *testing.T) {
	type fields struct {
		InvalidCause    string
		BookVersion     int64
		LastReceivedMS  int64
		InvalidatedAtMS int64
	}
	newer := snapFrame([][]string{{"100", "2"}}, [][]string{{"101", "2"}}, 1001)
	newer.Data.U, newer.Data.Seq = 2, 2
	for _, tc := range []struct {
		name    string
		events  []Event
		wantErr bool // of the last event
		want    fields
	}{
		{
			name:   "a snapshot keeps its earlier capture time",
			events: []Event{{Kind: KindSnapshot, Frame: newer, ReceivedAtMS: 1050}},
			want:   fields{BookVersion: 2, LastReceivedMS: 1050},
		},
		{
			name: "a second interrupt replaces cause and clock",
			events: []Event{
				{Kind: KindInterrupt, Reason: "disconnect", ReceivedAtMS: 1110},
				{Kind: KindInterrupt, Reason: "queue_overflow", ReceivedAtMS: 1120},
			},
			want: fields{InvalidCause: "queue_overflow", BookVersion: 3, LastReceivedMS: 1120, InvalidatedAtMS: 1120},
		},
		{
			name:   "an epoch switch leaves a syncing cause",
			events: []Event{{Kind: KindEpoch, Epoch: "bybit-book-2", ReceivedAtMS: 1110}},
			want:   fields{InvalidCause: book.ReasonSyncing, BookVersion: 2, LastReceivedMS: 1110},
		},
		{
			name: "a delta of an unknown epoch invalidates",
			events: []Event{{Kind: KindDelta, Epoch: "bybit-book-9", ReceivedAtMS: 1110,
				Frame: deltaFrame([][]string{{"100", "9"}}, nil, 1105)}},
			wantErr: true,
			want:    fields{InvalidCause: book.ReasonInvalidBook, BookVersion: 2, LastReceivedMS: 1110, InvalidatedAtMS: 1110},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := New(testConfig())
			if err := b.ApplySnapshot(snapFrame([][]string{{"100", "1"}}, [][]string{{"101", "1"}}, 1000), 1100); err != nil {
				t.Fatal(err)
			}
			var err error
			for _, ev := range tc.events {
				err = b.Apply(ev)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("last event: error %v, want error %v", err, tc.wantErr)
			}
			s := b.Save()
			if got := (fields{s.InvalidCause, s.BookVersion, s.LastReceivedMS, s.InvalidatedAtMS}); got != tc.want {
				t.Fatalf("saved %+v, want %+v", got, tc.want)
			}
		})
	}
}
