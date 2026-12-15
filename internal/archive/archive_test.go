package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

var market = Market{Exchange: "binance", Instrument: "BTC/USDT"}

const segMS = 1000

// stream returns raw envelope lines at 100 ms spacing from t=10_000:
// a snapshot, then deltas that add and delete levels.
func stream(n int) ([][]byte, []int64) {
	var lines [][]byte
	var at []int64
	add := func(t int64, s string) {
		lines = append(lines, []byte(s))
		at = append(at, t)
	}
	t := int64(10_000)
	add(t, fmt.Sprintf(`{"kind":"snapshot","epoch":"e1","lastUpdateId":100,"E":%d,"bids":[["90","1"]],"asks":[["100","1"]],"receivedAtMs":%d}`, t-1, t))
	for i := 1; i < n; i++ {
		t += 100
		qty := "2"
		if i%4 == 0 {
			qty = "0" // delete the level added three records ago
		}
		price := 80 + i%4
		add(t, fmt.Sprintf(`{"kind":"delta","epoch":"e1","U":%d,"u":%d,"E":%d,"b":[["%d","%s"]],"a":[],"receivedAtMs":%d}`,
			100+i, 100+i, t-1, price, qty, t))
	}
	return lines, at
}

// harness mirrors the market loop: rotate before a record that is due,
// apply it, archive it.
type harness struct {
	t     *testing.T
	store *MemStore
	w     *Writer
	b     *book.Book
	now   int64
}

func newHarness(t *testing.T, queue int) *harness {
	h := &harness{t: t, store: NewMemStore(), now: 9_500}
	h.b = book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: "e1", MaxAgeMS: 10_000})
	h.w = NewWriter(WriterConfig{
		Store: h.store, Market: market, RunID: "00000000000000aa",
		SegmentDuration: segMS * time.Millisecond, Lateness: 200 * time.Millisecond,
		QueueLen: queue, UploadBudget: 50 * time.Millisecond,
		NowMS: func() int64 { return h.now },
	})
	h.w.Start(h.b.Save())
	return h
}

func (h *harness) feed(line []byte, at int64) {
	if h.w.Due(at, len(line)) {
		h.w.Rotate(at, h.b.Save())
	}
	var e book.Event
	if err := json.Unmarshal(line, &e); err != nil {
		h.t.Fatal(err)
	}
	_ = h.b.Apply(e)
	first, last := e.U, e.UEnd
	if e.Kind == book.KindSnapshot {
		first, last = e.LastUpdateID, e.LastUpdateID
	}
	h.w.Append(line, at, e.Epoch, first, last, e.Kind == book.KindDelta || e.Kind == book.KindSnapshot)
	h.now = max(h.now, at)
}

// upload drains the queue synchronously.
func (h *harness) upload() {
	for {
		select {
		case seg := <-h.w.queue:
			h.w.upload(context.Background(), seg)
		default:
			return
		}
	}
}

func (h *harness) finish() {
	h.w.Finish()
	h.w.Run(context.Background(), time.Second)
}

func segments(t *testing.T, s *MemStore) []string {
	t.Helper()
	keys, err := s.List(context.Background(), market.Prefix())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, k := range keys {
		if strings.HasSuffix(k, segmentSuffix) {
			out = append(out, k)
		}
	}
	return out
}

func replay(t *testing.T, s Store, at int64) Result {
	t.Helper()
	res, err := Replay(context.Background(), s, market, at, at)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestReplayReproducesEveryIntermediateBook(t *testing.T) {
	h := newHarness(t, 64)
	lines, at := stream(40)
	reference := book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: "e1", MaxAgeMS: 10_000})
	var want []book.State
	for i, line := range lines {
		h.feed(line, at[i])
		var e book.Event
		_ = json.Unmarshal(line, &e)
		_ = reference.Apply(e)
		want = append(want, reference.State())
	}
	h.finish()
	segs := segments(t, h.store)
	if len(segs) < 3 {
		t.Fatalf("want several segments, got %d", len(segs))
	}
	for i := range lines {
		res := replay(t, h.store, at[i])
		if !res.Exact || !reflect.DeepEqual(*res.State, want[i]) {
			t.Fatalf("record %d at %d: exact=%v reason=%s\n got  %+v\n want %+v", i, at[i], res.Exact, res.Reason, res.State, want[i])
		}
	}
	// Replay from the empty book: before the first record, the run's first
	// segment starts from the syncing book.
	if res := replay(t, h.store, at[0]-1); !res.Exact || res.Ready || res.State.Quality != book.QualityInvalid {
		t.Fatalf("empty-state replay: %+v", res)
	}
	for k := 0; k+1 < len(segs); k++ {
		end, err := ReplaySegment(context.Background(), h.store, segs[k])
		if err != nil {
			t.Fatal(err)
		}
		next, err := Checkpoint(context.Background(), h.store, segs[k+1])
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(end, next) {
			t.Fatalf("segment %d does not end where segment %d starts", k, k+1)
		}
	}
	mfs, err := ListManifests(context.Background(), h.store, market)
	if err != nil {
		t.Fatal(err)
	}
	if !mfs[0].Gap || mfs[1].Gap {
		t.Fatalf("only the run's first segment has a gap: %+v %+v", mfs[0], mfs[1])
	}
	for i := 1; i < len(mfs); i++ {
		if mfs[i].OpenMS != mfs[i-1].CloseMS || mfs[i].Index != mfs[i-1].Index+1 {
			t.Fatalf("coverage not contiguous at %d: %+v after %+v", i, mfs[i], mfs[i-1])
		}
	}
	if r := mfs[1].Ranges; len(r) != 1 || r[0].Epoch != "e1" || r[0].FirstSeq == 0 || r[0].LastSeq < r[0].FirstSeq {
		t.Fatalf("sequence range not recorded: %+v", r)
	}
}

func TestDamagedSegmentsStopExactReplayUntilTheNextCheckpoint(t *testing.T) {
	cases := map[string]func(s *MemStore, seg string){
		"both objects":  func(s *MemStore, seg string) { _ = s.Delete(context.Background(), []string{seg, ManifestKey(seg)}) },
		"object only":   func(s *MemStore, seg string) { _ = s.Delete(context.Background(), []string{seg}) },
		"manifest only": func(s *MemStore, seg string) { _ = s.Delete(context.Background(), []string{ManifestKey(seg)}) },
		"flipped byte": func(s *MemStore, seg string) {
			b, _ := s.Get(context.Background(), seg)
			b[len(b)/2] ^= 0xff
			_ = s.Put(context.Background(), seg, b)
		},
		"unparsable manifest": func(s *MemStore, seg string) { _ = s.Put(context.Background(), ManifestKey(seg), []byte("{")) },
	}
	wantReason := map[string]string{
		"both objects": ReasonMissingSegment, "object only": ReasonMissingSegment, "manifest only": ReasonMissingSegment,
		"flipped byte": ReasonCorruptSegment, "unparsable manifest": ReasonCorruptSegment,
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 64)
			lines, at := stream(40)
			for i, line := range lines {
				h.feed(line, at[i])
			}
			h.finish()
			mfs, _ := ListManifests(context.Background(), h.store, market)
			victim, after := mfs[1], mfs[2]
			damage(h.store, victim.SegmentKey())
			res := replay(t, h.store, victim.OpenMS+50)
			if res.Exact || res.Reason != wantReason[name] || res.ResumeAtMS != after.OpenMS {
				t.Fatalf("inside damaged segment: %+v", res)
			}
			if res := replay(t, h.store, after.OpenMS); !res.Exact {
				t.Fatalf("replay does not resume at the next checkpoint: %+v", res)
			}
			if res := replay(t, h.store, mfs[0].OpenMS+50); !res.Exact {
				t.Fatalf("segment before the damage became inexact: %+v", res)
			}
		})
	}
}

func TestRetentionBoundary(t *testing.T) {
	h := newHarness(t, 64)
	lines, at := stream(40)
	for i, line := range lines {
		h.feed(line, at[i])
	}
	h.finish()
	mfs, _ := ListManifests(context.Background(), h.store, market)
	// Choose now so that only the first segment is past the cutoff.
	now := mfs[1].OpenMS + Retention.Milliseconds() + segMS + pruneSlack.Milliseconds()
	n, err := Prune(context.Background(), h.store, segMS*time.Millisecond, now)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d (%v), want exactly the first segment", n, err)
	}
	res, err := Replay(context.Background(), h.store, market, mfs[0].OpenMS+50, now)
	if err != nil || res.Exact || res.Reason != ReasonRetention || res.ResumeAtMS != mfs[1].OpenMS {
		t.Fatalf("before the boundary: %+v %v", res, err)
	}
	res, err = Replay(context.Background(), h.store, market, mfs[1].OpenMS+50, now)
	if err != nil || !res.Exact {
		t.Fatalf("after the boundary: %+v %v", res, err)
	}
}

func TestUploadFailureIsAnIncompleteIntervalCarriedByTheNextManifest(t *testing.T) {
	h := newHarness(t, 64)
	lines, at := stream(40)
	failed := false
	for i, line := range lines {
		h.feed(line, at[i])
		h.store.Fail = nil
		if h.w.next == 3 && !failed { // segment 1 is closed and queued
			failed = true
			h.store.Fail = errors.New("s3 down")
		}
		h.upload()
	}
	h.store.Fail = nil
	h.finish()
	st := h.w.Status()
	if st.Failed != 1 || st.IncompleteMS <= 0 || len(st.RecentIncomplete) != 1 {
		t.Fatalf("status does not show the failure: %+v", st)
	}
	mfs, _ := ListManifests(context.Background(), h.store, market)
	if mfs[1].Index != 2 || !mfs[1].Gap || len(mfs[1].Incomplete) != 1 {
		t.Fatalf("next manifest does not carry the gap: %+v", mfs[1])
	}
	lost := mfs[1].Incomplete[0]
	res := replay(t, h.store, lost.FromMS+10)
	if res.Exact || res.ResumeAtMS != mfs[1].OpenMS {
		t.Fatalf("replay inside the failed interval: %+v", res)
	}
	if res := replay(t, h.store, mfs[1].OpenMS); !res.Exact {
		t.Fatalf("replay after the failure: %+v", res)
	}
	if len(mfs) > 2 && (mfs[2].Gap || len(mfs[2].Incomplete) != 0) {
		t.Fatalf("interval carried twice: %+v", mfs[2])
	}
}

func TestQueueOverflowDropsWholeSegments(t *testing.T) {
	h := newHarness(t, 1)
	lines, at := stream(40)
	for i, line := range lines {
		h.feed(line, at[i])
		if h.w.Status().Dropped > 0 {
			h.upload() // the uploader catches up only after a drop
		}
	}
	h.finish()
	if h.w.Status().Dropped == 0 {
		t.Fatal("no segment dropped with a one-slot queue")
	}
	mfs, _ := ListManifests(context.Background(), h.store, market)
	jump := -1
	for i := 1; i < len(mfs); i++ {
		if mfs[i].Index != mfs[i-1].Index+1 {
			jump = i
		}
	}
	if jump < 0 || !mfs[jump].Gap {
		t.Fatalf("index chain does not expose the drops: %+v", mfs)
	}
	res := replay(t, h.store, mfs[jump-1].CloseMS+10)
	if res.Exact || res.ResumeAtMS != mfs[jump].OpenMS {
		t.Fatalf("replay inside dropped segments: %+v", res)
	}
}

func TestSilentSegmentsRotateAndLateRecordsAreIncomplete(t *testing.T) {
	h := newHarness(t, 64)
	lines, at := stream(3)
	for i, line := range lines {
		h.feed(line, at[i])
	}
	for range 3 {
		h.now += segMS + 200
		h.w.Tick(h.b.Save)
	}
	// A record stamped before the current segment opened arrives late.
	late := []byte(fmt.Sprintf(`{"kind":"delta","epoch":"e1","U":103,"u":103,"E":%d,"b":[["70","1"]],"a":[],"receivedAtMs":%d}`, at[2]+99, at[2]+100))
	h.feed(late, at[2]+100)
	h.finish()
	mfs, _ := ListManifests(context.Background(), h.store, market)
	if len(mfs) < 4 || mfs[1].Records != 0 || mfs[2].Records != 0 {
		t.Fatalf("silent market did not rotate: %+v", mfs)
	}
	for i := 1; i < len(mfs); i++ {
		if mfs[i].OpenMS != mfs[i-1].CloseMS || mfs[i].CloseMS <= mfs[i].OpenMS {
			t.Fatalf("coverage broken at %d: %+v", i, mfs)
		}
	}
	if st := h.w.Status(); st.LateRecords != 1 {
		t.Fatalf("late record not counted: %+v", st)
	}
	if res := replay(t, h.store, at[2]+150); res.Exact || res.Reason != ReasonArchiveGap {
		t.Fatalf("replay over a late record's interval: %+v", res)
	}
}

func TestKeysAreSanitizedAndOrdered(t *testing.T) {
	m := Market{Exchange: "../x", Instrument: "BTC/USDT"}
	if p := m.Prefix(); strings.Count(p, "/") != 3 || p != "l2/..-x/BTC-USDT/" {
		t.Fatalf("prefix escapes: %s", p)
	}
	a := segmentKey(market, 999, "aa", 1)
	b := segmentKey(market, 1000, "aa", 2)
	if !(a < b) {
		t.Fatalf("keys not ordered by time: %s %s", a, b)
	}
	if ms, ok := keyOpenMS(ManifestKey(b)); !ok || ms != 1000 {
		t.Fatalf("open time not parsed from %s", b)
	}
}

func TestIncompleteIntervalsMergeOutOfOrder(t *testing.T) {
	var list []Interval
	list, _ = mergeIncomplete(list, Interval{5000, 6000}) // a queue-full drop
	list, _ = mergeIncomplete(list, Interval{1000, 2000}) // an older upload failure
	list, _ = mergeIncomplete(list, Interval{2000, 3000}) // adjacent: merges
	want := []Interval{{1000, 3000}, {5000, 6000}}
	if !reflect.DeepEqual(list, want) {
		t.Fatalf("merged %v, want %v", list, want)
	}
	rest := subtractIntervals([]Interval{{1000, 3000}, {5000, 7000}}, []Interval{{1000, 3000}, {5000, 6000}})
	if !reflect.DeepEqual(rest, []Interval{{6000, 7000}}) {
		t.Fatalf("after carrying, pending %v", rest)
	}
}

// TestShutdownDrainIsBoundedWithStorageDown checks that Run gives up on an
// in-flight upload at the drain deadline and records what it could not write.
func TestShutdownDrainIsBoundedWithStorageDown(t *testing.T) {
	store := NewMemStore()
	store.Fail = errors.New("s3 down")
	w := NewWriter(WriterConfig{Store: store, Market: market, SegmentDuration: time.Second, UploadBudget: time.Hour})
	b := book.New(book.Config{Epoch: "e1", MaxAgeMS: 1000})
	w.Start(b.Save())
	w.Rotate(w.cfg.NowMS()+1, b.Save())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx, 200*time.Millisecond); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	w.Finish()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("drain did not stop at its deadline")
	}
	if st := w.Status(); st.Failed != 2 || len(st.RecentIncomplete) == 0 {
		t.Fatalf("unwritten segments not recorded: %+v", st)
	}
}

// TestOversizeCheckpointFailsAtWriteTime checks that a segment the reader
// would reject is never stored and reported as written: the writer fails it
// and records the interval as incomplete.
func TestOversizeCheckpointFailsAtWriteTime(t *testing.T) {
	saved := book.New(book.Config{Epoch: "e1", MaxAgeMS: 1000}).Save()
	saved.RetiredEpochs = []string{strings.Repeat("x", maxSegmentBytes)}
	if _, _, err := encodeSegment(saved, nil); !errors.Is(err, errOversize) {
		t.Fatalf("oversize header encoded: %v", err)
	}

	store := NewMemStore()
	w := NewWriter(WriterConfig{Store: store, Market: market, SegmentDuration: time.Second})
	w.Start(saved)
	w.Finish()
	w.Run(context.Background(), time.Second)
	if st := w.Status(); st.Written != 0 || st.Failed != 1 || len(st.RecentIncomplete) != 1 {
		t.Fatalf("oversize segment not failed: %+v", st)
	}
	if keys := segments(t, store); len(keys) != 0 {
		t.Fatalf("oversize segment stored: %v", keys)
	}
}
