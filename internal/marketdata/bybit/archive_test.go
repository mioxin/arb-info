package bybit

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
)

// scriptedEvents walks every reducer path a checkpoint must carry: a
// snapshot, deltas, a duplicate and a stale snapshot, an interrupt with a
// pre-loss snapshot, recovery, an epoch switch and a retired-epoch delta.
func scriptedEvents() []Event {
	bids := [][]string{{"100.0", "1"}, {"99.5", "2"}}
	asks := [][]string{{"100.5", "1"}, {"101", "3"}}
	snap := func(u, seq uint64, cts, at int64, epoch string) Event {
		f := snapFrame(bids, asks, cts)
		f.Data.U, f.Data.Seq = u, seq
		return Event{Kind: KindSnapshot, Frame: f, ReceivedAtMS: at, Epoch: epoch}
	}
	delta := func(u, seq uint64, cts, at int64, epoch string, b [][]string) Event {
		f := deltaFrame(b, nil, cts)
		f.Data.U, f.Data.Seq = u, seq
		return Event{Kind: KindDelta, Frame: f, ReceivedAtMS: at, Epoch: epoch}
	}
	return []Event{
		snap(1, 10, 1000, 1001, ""),
		delta(2, 11, 1010, 1011, "", [][]string{{"99.5", "0"}, {"99", "4"}}),
		snap(1, 10, 1000, 1012, ""), // duplicate
		delta(3, 12, 1020, 1021, "", [][]string{{"100.0", "5"}}),
		{Kind: KindInterrupt, Reason: book.ReasonSyncing, ReceivedAtMS: 1030},
		snap(4, 13, 1025, 1031, ""), // taken before the loss: kept out
		snap(5, 14, 1040, 1041, ""),
		{Kind: KindEpoch, Epoch: "bybit-book-2", ReceivedAtMS: 1050},
		delta(6, 15, 1045, 1051, "bybit-book-1", [][]string{{"98", "1"}}), // retired epoch
		snap(1, 1, 1060, 1061, "bybit-book-2"),
		delta(2, 2, 1070, 1071, "bybit-book-2", [][]string{{"99.9", "1"}}),
	}
}

func replayed(t *testing.T, events []Event) *Book {
	t.Helper()
	b := New(testConfig())
	for _, ev := range events {
		_ = b.Apply(ev)
	}
	return b
}

// TestRestoreOfSaveContinuesIdentically is the checkpoint property: at
// every point of the script, a book restored from its JSON checkpoint makes
// the same decision as the original for every later event.
func TestRestoreOfSaveContinuesIdentically(t *testing.T) {
	events := scriptedEvents()
	// The script must end on a live book in the second epoch, or the
	// property would hold vacuously.
	if st := replayed(t, events).State(); st.Quality != book.QualityReady || st.Epoch != "bybit-book-2" || len(st.Bids) != 3 {
		t.Fatalf("script does not reach the recovered second epoch: %+v", st)
	}
	for k := 0; k <= len(events); k++ {
		orig := replayed(t, events[:k])
		raw, err := json.Marshal(NewReducer(orig).Save().Value)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := OrderbookFormat.Restore(raw)
		if err != nil {
			t.Fatalf("prefix %d: restore: %v", k, err)
		}
		if got := restored.State(); !reflect.DeepEqual(got, orig.State()) {
			t.Fatalf("prefix %d: restored state differs:\n got %+v\nwant %+v", k, got, orig.State())
		}
		for i, ev := range events[k:] {
			line, err := json.Marshal(wireOf(ev))
			if err != nil {
				t.Fatal(err)
			}
			rec, err := restored.Decode(line)
			if err != nil {
				t.Fatalf("prefix %d event %d: decode: %v", k, k+i, err)
			}
			errA, errB := orig.Apply(ev), restored.Apply(rec)
			if (errA == nil) != (errB == nil) {
				t.Fatalf("prefix %d event %d: errors differ: %v vs %v", k, k+i, errA, errB)
			}
			want := NewReducer(orig).Save()
			if got := restored.Save(); !reflect.DeepEqual(got, want) {
				t.Fatalf("prefix %d event %d: diverged:\n got %+v\nwant %+v", k, k+i, got, want)
			}
		}
	}
}

func TestRestoreRejectsDamagedCheckpoints(t *testing.T) {
	good := replayed(t, scriptedEvents()[:2]).Save()
	cases := map[string]func(*Saved){
		"repeated level":    func(s *Saved) { s.Bids = append(s.Bids, book.Level{Price: "100.00", Quantity: "1"}) },
		"zero quantity":     func(s *Saved) { s.Asks[0].Quantity = "0" },
		"counter range":     func(s *Saved) { s.BookVersion = -1 },
		"missing defaults":  func(s *Saved) { s.Config.Venue = "" },
		"malformed decimal": func(s *Saved) { s.Bids[0].Price = "1e3" },
	}
	for name, damage := range cases {
		s := good
		s.Bids = append([]book.Level(nil), good.Bids...)
		s.Asks = append([]book.Level(nil), good.Asks...)
		damage(&s)
		if _, err := Restore(s); err == nil {
			t.Errorf("%s: damaged checkpoint restored", name)
		}
	}
}

// wireOf renders an event as the recorded line the archive holds.
func wireOf(ev Event) map[string]any {
	m := map[string]any{"receivedAtMs": ev.ReceivedAtMS}
	if ev.Epoch != "" {
		m["epoch"] = ev.Epoch
	}
	switch ev.Kind {
	case KindInterrupt:
		m["kind"] = KindInterrupt
		m["reason"] = ev.Reason
	case KindEpoch:
		m["kind"] = KindEpoch
	default:
		m["topic"], m["type"], m["ts"], m["cts"], m["data"] = ev.Frame.Topic, ev.Frame.Type, ev.Frame.TS, ev.Frame.CTS, ev.Frame.Data
	}
	return m
}

// TestBybitSegmentReplaysThroughTheArchive writes the script through the
// archive writer as bybit-orderbook-v1 and replays it: at every record time
// replay reproduces the live book's state.
func TestBybitSegmentReplaysThroughTheArchive(t *testing.T) {
	events := scriptedEvents()
	market := archive.Market{Exchange: "bybit", Instrument: "BTC/USDT"}
	store := archive.NewMemStore()
	now := int64(900)
	w := archive.NewWriter(archive.WriterConfig{Store: store, Market: market, SegmentDuration: 25 * time.Millisecond,
		NowMS: func() int64 { return now }})
	live := NewReducer(New(testConfig()))
	w.Start(live.Save())
	states := map[int64]book.State{}
	for _, ev := range events {
		line, err := json.Marshal(wireOf(ev))
		if err != nil {
			t.Fatal(err)
		}
		rec, err := live.Decode(line)
		if err != nil {
			t.Fatal(err)
		}
		if w.Due(rec.AtMS, len(line)) {
			w.Rotate(rec.AtMS, live.Save())
		}
		_ = live.Apply(rec)
		w.Append(line, rec.AtMS, rec.Epoch, rec.FirstSeq, rec.LastSeq, rec.HasSeq)
		states[rec.AtMS] = live.State()
	}
	now = 2_000
	w.Finish()
	w.Run(context.Background(), time.Second)
	if st := w.Status(); st.Written < 2 || st.Failed != 0 {
		t.Fatalf("archive status: %+v", st)
	}
	formats := archive.NewFormats(OrderbookFormat)
	for at, want := range states {
		res, err := archive.Replay(context.Background(), store, formats, market, at, at)
		if err != nil || !res.Exact || !reflect.DeepEqual(*res.State, want) {
			t.Fatalf("replay at %d: err=%v res=%+v\nwant %+v", at, err, res, want)
		}
	}
}

// TestSnapshotHistoryStaysBounded checks that snapshots below the applied
// sequence leave the history, so one long epoch keeps a small checkpoint.
func TestSnapshotHistoryStaysBounded(t *testing.T) {
	b := New(testConfig())
	for i := int64(1); i <= 1000; i++ {
		f := snapFrame([][]string{{"100", "1"}}, [][]string{{"101", "1"}}, 1000+i)
		f.Data.U, f.Data.Seq = uint64(i), uint64(i)
		if err := b.ApplySnapshot(f, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(b.Save().SnapshotHistory); n > 1 {
		t.Fatalf("snapshot history holds %d frames after 1000 advancing snapshots", n)
	}
}
