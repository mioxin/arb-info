package okx

import (
	"reflect"
	"testing"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

func testConfig() l2.Config {
	return l2.Config{Mode: "synthetic", Venue: "okx", Symbol: "BTC-USDT", Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1, Epoch: "e1", MaxAgeMS: 500}
}

var at int64 = 1000

func ev(kind string, prev, seq int64, bid string) Event {
	at++
	e := Event{Kind: kind, InstID: "BTC-USDT", PrevSeq: prev, Seq: seq, EventMS: at, ReceivedAtMS: at}
	if bid != "" {
		e.Bids = []book.Level{{Price: "100", Quantity: bid}}
	}
	if kind == KindSnapshot {
		e.Asks = []book.Level{{Price: "101", Quantity: "1"}}
	}
	return e
}

// TestUpdateLinkRules walks each sequence rule from a snapshot at seqId
// 10 and checks the book's cause, applied seqId and bid.
func TestUpdateLinkRules(t *testing.T) {
	type want struct {
		reason string // "" means ready
		seq    int64
		bid    string
	}
	keepAlive := ev(KindUpdate, 10, 10, "")
	for name, tc := range map[string]struct {
		updates []Event
		want    want
	}{
		"link":                          {[]Event{ev(KindUpdate, 10, 15, "2")}, want{"", 15, "2"}},
		"documented reset (seq drops)":  {[]Event{ev(KindUpdate, 10, 3, "2"), ev(KindUpdate, 3, 4, "3")}, want{"", 4, "3"}},
		"keep-alive":                    {[]Event{keepAlive}, want{"", 10, "1"}},
		"repeat of the last update":     {[]Event{ev(KindUpdate, 10, 15, "2"), ev(KindUpdate, 10, 15, "7")}, want{"", 15, "2"}},
		"gap":                           {[]Event{ev(KindUpdate, 11, 15, "2")}, want{l2.CauseGap, 10, ""}},
		"covered by the snapshot":       {[]Event{ev(KindUpdate, 8, 10, "2")}, want{l2.CauseGap, 10, ""}},
		"levels under a repeated seqId": {[]Event{ev(KindUpdate, 10, 10, "2")}, want{book.ReasonInvalidBook, 10, ""}},
		"invalid book drops updates":    {[]Event{ev(KindUpdate, 11, 15, "2"), ev(KindUpdate, 15, 16, "3")}, want{l2.CauseGap, 10, ""}},
	} {
		b := New(testConfig())
		if err := b.Apply(ev(KindSnapshot, -1, 10, "1")); err != nil {
			t.Fatal(err)
		}
		for _, u := range tc.updates {
			if err := b.Apply(u); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		st := b.State()
		if st.Reason != tc.want.reason || b.lastSeq != tc.want.seq {
			t.Errorf("%s: reason %q seq %d, want %q %d", name, st.Reason, b.lastSeq, tc.want.reason, tc.want.seq)
		}
		if tc.want.bid != "" && (len(st.Bids) != 1 || st.Bids[0].Quantity != tc.want.bid) {
			t.Errorf("%s: bids %v, want quantity %s", name, st.Bids, tc.want.bid)
		}
	}
}

func TestKeepAliveDoesNotRenewFreshness(t *testing.T) {
	b := New(testConfig())
	snap := ev(KindSnapshot, -1, 10, "1")
	if err := b.Apply(snap); err != nil {
		t.Fatal(err)
	}
	ka := ev(KindUpdate, 10, 10, "")
	ka.EventMS, ka.ReceivedAtMS = snap.EventMS+400, snap.EventMS+400
	if err := b.Apply(ka); err != nil {
		t.Fatal(err)
	}
	if ok, why := b.Readiness(snap.EventMS + 501); ok || why != book.ReasonStaleBook {
		t.Fatalf("keep-alive renewed freshness: %v %s", ok, why)
	}
}

func TestSupersededSnapshotIsIgnored(t *testing.T) {
	b := New(testConfig())
	fresh := ev(KindSnapshot, -1, 10, "1")
	if err := b.Apply(fresh); err != nil {
		t.Fatal(err)
	}
	older := ev(KindSnapshot, -1, 20, "5") // newer seqId, older venue time
	older.EventMS = fresh.EventMS - 1
	repeat := fresh
	repeat.ReceivedAtMS++
	for _, s := range []Event{older, repeat} {
		if err := b.Apply(s); err != nil {
			t.Fatal(err)
		}
		if b.Version() != 1 || b.lastSeq != 10 {
			t.Fatalf("superseded snapshot applied: version %d seq %d", b.Version(), b.lastSeq)
		}
	}
}

func TestEpochMismatchInvalidatesUpdates(t *testing.T) {
	b := New(testConfig())
	if err := b.Apply(ev(KindSnapshot, -1, 10, "1")); err != nil {
		t.Fatal(err)
	}
	u := ev(KindUpdate, 10, 11, "2")
	u.Epoch = "e9"
	if err := b.Apply(u); err == nil || b.State().Reason != book.ReasonInvalidBook {
		t.Fatalf("foreign epoch: %v reason %q", err, b.State().Reason)
	}
}

// TestRetiredEpochUpdateIsSkipped sends an update that links to the live
// book but carries the retired epoch: only the epoch label keeps it out.
func TestRetiredEpochUpdateIsSkipped(t *testing.T) {
	b := New(testConfig())
	next := ev(KindEpoch, 0, 0, "")
	next.Epoch = "e2"
	snapshot := ev(KindSnapshot, -1, 10, "1")
	snapshot.Epoch = "e2"
	for _, e := range []Event{next, snapshot} {
		if err := b.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	want := b.Save()
	stale := ev(KindUpdate, 10, 11, "9")
	stale.Epoch = "e1"
	if err := b.Apply(stale); err != nil {
		t.Fatal(err)
	}
	if got := b.Save(); !reflect.DeepEqual(got, want) {
		t.Fatalf("retired epoch update changed the book:\n got %+v\nwant %+v", got, want)
	}
}

func TestRestoreRejectsInconsistentLink(t *testing.T) {
	b := New(testConfig())
	if err := b.Apply(ev(KindSnapshot, -1, 10, "1")); err != nil {
		t.Fatal(err)
	}
	for name, damage := range map[string]func(*Saved){
		"no sequence":   func(s *Saved) { s.HasSeq = false },
		"negative seq":  func(s *Saved) { s.LastSeq = -1 },
		"prev below -1": func(s *Saved) { s.LastPrev = -2 },
	} {
		s := b.Save()
		damage(&s)
		if _, err := Restore(s); err == nil {
			t.Errorf("%s: damaged checkpoint restored", name)
		}
	}
}
