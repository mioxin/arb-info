package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

var formats = NewFormats(BinanceDepth)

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
	r     Reducer
	now   int64
}

func newHarness(t *testing.T, queue int) *harness {
	h := &harness{t: t, store: NewMemStore(), now: 9_500}
	h.r = NewBinanceReducer(book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: "e1", MaxAgeMS: 10_000}))
	h.w = NewWriter(WriterConfig{
		Store: h.store, Market: market, RunID: "00000000000000aa",
		SegmentDuration: segMS * time.Millisecond, Lateness: 200 * time.Millisecond,
		QueueLen: queue, UploadBudget: 50 * time.Millisecond,
		NowMS: func() int64 { return h.now },
	})
	h.w.Start(h.r.Save())
	return h
}

func (h *harness) feed(line []byte, at int64) {
	if h.w.Due(at, len(line)) {
		h.w.Rotate(at, h.r.Save())
	}
	rec, err := h.r.Decode(line)
	if err != nil {
		h.t.Fatal(err)
	}
	_ = h.r.Apply(rec)
	h.w.Append(line, at, rec.Epoch, rec.FirstSeq, rec.LastSeq, rec.HasSeq)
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
	res, err := Replay(context.Background(), s, formats, market, at, at)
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
		end, err := ReplaySegment(context.Background(), h.store, formats, segs[k])
		if err != nil {
			t.Fatal(err)
		}
		next, err := Checkpoint(context.Background(), h.store, formats, segs[k+1])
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
	res, err := Replay(context.Background(), h.store, formats, market, mfs[0].OpenMS+50, now)
	if err != nil || res.Exact || res.Reason != ReasonRetention || res.ResumeAtMS != mfs[1].OpenMS {
		t.Fatalf("before the boundary: %+v %v", res, err)
	}
	res, err = Replay(context.Background(), h.store, formats, market, mfs[1].OpenMS+50, now)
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

// TestStoreOutage takes the store away just before a segment closes. A
// restart of the store must cost nothing. A longer outage loses segments,
// each recorded as failed: with uploads that take longer than a segment the
// queue would fill and drop them.
func TestStoreOutage(t *testing.T) {
	cases := []struct {
		name            string
		segment, outage time.Duration
		failed          int64
	}{
		{name: "restart", segment: time.Minute, outage: 18 * time.Second},
		{name: "slow restart", segment: time.Minute, outage: 40 * time.Second},
		{name: "outage", segment: time.Minute, outage: 100 * time.Second, failed: 1},
		{name: "outage with short segments", segment: 5 * time.Second, outage: 62 * time.Second, failed: 12},
	}
	saved := NewBinanceReducer(book.New(book.Config{Epoch: "e1", MaxAgeMS: 1000})).Save()
	// The shared encoder must not be set up inside a synctest bubble.
	if _, _, err := encodeSegment(saved, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := NewMemStore()
				setFail := func(err error) {
					store.mu.Lock()
					defer store.mu.Unlock()
					store.Fail = err
				}
				var logs bytes.Buffer
				w := NewWriter(WriterConfig{Store: store, Market: market, SegmentDuration: c.segment, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
				if w.cfg.UploadBudget >= w.cfg.SegmentDuration {
					t.Fatalf("budget %v is not below the segment length %v", w.cfg.UploadBudget, w.cfg.SegmentDuration)
				}
				w.Start(saved)
				done := make(chan struct{})
				go func() { w.Run(t.Context(), time.Second); close(done) }()

				time.Sleep(c.segment)
				from := w.cfg.NowMS()
				setFail(errors.New("s3 down"))
				time.AfterFunc(c.outage, func() { setFail(nil) })
				const segments = 20
				for range segments - 1 {
					w.Rotate(w.cfg.NowMS(), saved)
					time.Sleep(c.segment)
				}
				w.Finish()
				<-done

				st := w.Status()
				if st.Failed != c.failed || st.Dropped != 0 || st.Written != segments-c.failed {
					t.Fatalf("written %d, failed %d, dropped %d, want %d failed and none dropped", st.Written, st.Failed, st.Dropped, c.failed)
				}
				// The failed segments and the one that the store came back for.
				if n := strings.Count(logs.String(), "trying again"); int64(n) != c.failed+1 {
					t.Fatalf("%d segments logged a first failed attempt, want %d:\n%s", n, c.failed+1, logs.String())
				}
				if c.failed == 0 {
					return
				}
				want := []Interval{{from - c.segment.Milliseconds(), from + (c.failed-1)*c.segment.Milliseconds()}}
				if !reflect.DeepEqual(st.RecentIncomplete, want) {
					t.Fatalf("incomplete %v, want %v", st.RecentIncomplete, want)
				}
			})
		})
	}
}

// The errors of the store are logged and shown in the status.
func TestStoreErrorsHideCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-key-secret")
	store, err := NewS3StoreFromConfig(t.Context(), S3Config{Endpoint: "http://user:url-secret@127.0.0.1:1", Region: "r", Bucket: "b"})
	if err != nil {
		t.Fatal(err)
	}
	err = store.Put(t.Context(), "key", []byte("x"))
	if err == nil {
		t.Fatal("stored without a server")
	}
	for _, secret := range []string{"test-key-id", "test-key-secret", "url-secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error shows %s: %v", secret, err)
		}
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
		h.w.Tick(h.r.Save)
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
	r := NewBinanceReducer(book.New(book.Config{Epoch: "e1", MaxAgeMS: 1000}))
	w.Start(r.Save())
	w.Rotate(w.cfg.NowMS()+1, r.Save())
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
	saved := NewBinanceReducer(book.New(book.Config{Epoch: "e1", MaxAgeMS: 1000})).Save()
	value := saved.Value.(book.Saved)
	value.RetiredEpochs = []string{strings.Repeat("x", maxSegmentBytes)}
	saved.Value = value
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

// goldenDir holds a binance-depth-v1 segment and manifest written by the
// pre-seam code (c17c686), with the states that code published.
const goldenDir = "../../testdata/archive/binance-depth-v1"

var goldenLines = []string{
	`{"kind":"delta","epoch":"e1","U":99,"u":101,"E":1001,"b":[["99.5","1"]],"a":[],"receivedAtMs":1002}`,
	`{"kind":"snapshot","epoch":"e1","lastUpdateId":100,"E":1003,"bids":[["99","2"],["98.5","1"]],"asks":[["100","1"],["101","3"]],"receivedAtMs":1004}`,
	`{"kind":"delta","epoch":"e1","U":102,"u":103,"E":1005,"b":[["99","0"]],"a":[["100.5","2"]],"receivedAtMs":1006}`,
	`not json`,
	`{"kind":"interrupt","reason":"reconnect","receivedAtMs":1008}`,
	`{"kind":"epoch","epoch":"e2","receivedAtMs":1009}`,
	`{"kind":"snapshot","epoch":"e2","lastUpdateId":200,"E":1010,"bids":[["97","1"]],"asks":[["102","1"]],"receivedAtMs":1011}`,
}

// TestBinanceDepthGoldenSegment pins binance-depth-v1 to the bytes the
// pre-seam code wrote: the current writer produces the same segment and
// manifest from the same records, and replay reads the stored segment to
// the states the old code published.
func TestBinanceDepthGoldenSegment(t *testing.T) {
	const name = "0000000001000-00000000000000aa-000000"
	golden := Market{Exchange: "binance", Instrument: "BTC/USDT"}
	stored := map[string][]byte{}
	for _, suffix := range []string{segmentSuffix, manifestSuffix} {
		data, err := os.ReadFile(filepath.Join(goldenDir, name+suffix))
		if err != nil {
			t.Fatal(err)
		}
		stored[golden.Prefix()+name+suffix] = data
	}

	now := int64(1_000)
	store := NewMemStore()
	w := NewWriter(WriterConfig{Store: store, Market: golden, RunID: "00000000000000aa",
		SegmentDuration: time.Hour, NowMS: func() int64 { return now }})
	r := NewBinanceReducer(book.New(book.Config{Mode: "synthetic", Venue: "binance", Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1, Epoch: "e1", MaxAgeMS: 10_000}))
	w.Start(r.Save())
	for _, l := range goldenLines {
		rec, err := r.Decode([]byte(l))
		if err != nil {
			w.Append([]byte(l), w.LastAt(), "", 0, 0, false)
			continue
		}
		_ = r.Apply(rec)
		w.Append([]byte(l), rec.AtMS, rec.Epoch, rec.FirstSeq, rec.LastSeq, rec.HasSeq)
	}
	now = 2_000
	w.Finish()
	w.Run(context.Background(), time.Second)
	// Compare content, not compressed bytes: the zstd output may change
	// with the compressor version while the format stays the same.
	key := golden.Prefix() + name
	gotSeg, err := store.Get(context.Background(), key+segmentSuffix)
	if err != nil {
		t.Fatal(err)
	}
	gotPlain, err1 := zstdDecoder().DecodeAll(gotSeg, nil)
	wantPlain, err2 := zstdDecoder().DecodeAll(stored[key+segmentSuffix], nil)
	if err1 != nil || err2 != nil || !bytes.Equal(gotPlain, wantPlain) {
		t.Fatalf("segment content differs from the pre-seam content (%v %v):\n got %s\nwant %s", err1, err2, gotPlain, wantPlain)
	}
	gotMf, err := store.Get(context.Background(), key+manifestSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := maskBlob(t, gotMf), maskBlob(t, stored[key+manifestSuffix]); !reflect.DeepEqual(a, b) {
		t.Fatalf("manifest differs from the pre-seam manifest:\n got %+v\nwant %+v", a, b)
	}

	var expected struct {
		AtMS     int64      `json:"at_ms"`
		State    book.State `json:"state"`
		MidAtMS  int64      `json:"mid_at_ms"`
		MidState book.State `json:"mid_state"`
	}
	raw, err := os.ReadFile(filepath.Join(goldenDir, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &expected); err != nil {
		t.Fatal(err)
	}
	old := NewMemStore()
	for key, data := range stored {
		if err := old.Put(context.Background(), key, data); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		at   int64
		want book.State
	}{{expected.MidAtMS, expected.MidState}, {expected.AtMS, expected.State}} {
		res, err := Replay(context.Background(), old, formats, golden, c.at, c.at)
		if err != nil || !res.Exact || !reflect.DeepEqual(*res.State, c.want) {
			t.Fatalf("replay of the stored segment at %d: err=%v res=%+v want %+v", c.at, err, res, c.want)
		}
	}
}

// TestReplayCutFollowsTheLiveDecodeRule checks that a line the reducer
// cannot decode never ends the replayed prefix, whatever time it appears
// to carry: the live loop archived it without moving its clock.
func TestReplayCutFollowsTheLiveDecodeRule(t *testing.T) {
	h := newHarness(t, 4)
	h.feed([]byte(`{"kind":"snapshot","epoch":"e1","lastUpdateId":100,"E":10000,"bids":[["99","2"]],"asks":[["100","1"]],"receivedAtMs":10001}`), 10_001)
	h.w.Append([]byte(`{"kind":"bogus","receivedAtMs":99999999}`), h.w.LastAt(), "e1", 0, 0, false)
	h.feed([]byte(`{"kind":"delta","epoch":"e1","U":101,"u":101,"E":10002,"b":[["98","1"]],"a":[],"receivedAtMs":10003}`), 10_003)
	h.now = 20_000
	h.w.Finish()
	h.w.Run(context.Background(), time.Second)
	res := replay(t, h.store, 10_003)
	if !res.Exact || res.Applied != 3 || res.Rejected != 1 || len(res.State.Bids) != 2 {
		t.Fatalf("replay past an undecodable line: %+v", res)
	}
}

// maskBlob decodes a manifest without the fields derived from compressed bytes.
func maskBlob(t *testing.T, raw []byte) Manifest {
	t.Helper()
	var mf Manifest
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatal(err)
	}
	mf.SHA256, mf.Bytes = "", 0
	return mf
}
