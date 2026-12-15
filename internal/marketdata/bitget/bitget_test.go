package bitget

import (
	"testing"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

func testConfig() l2.Config {
	return l2.Config{Mode: "synthetic", Venue: "bitget", Symbol: "BTCUSDT", Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1, Epoch: "e1", MaxAgeMS: 500}
}

var at int64 = 1000

func ev(kind string, pseq, seq uint64, bid string) Event {
	at++
	e := Event{Kind: kind, Symbol: "BTCUSDT", Pseq: pseq, Seq: seq, EventMS: at, ReceivedAtMS: at}
	if bid != "" {
		e.Bids = []book.Level{{Price: "100", Quantity: bid}}
	}
	if kind == KindSnapshot {
		e.Asks = []book.Level{{Price: "101", Quantity: "1"}}
	}
	return e
}

// TestUpdateLinkRules walks each sequence rule from a snapshot at seq 100
// and checks the book's quality, cause and applied seq.
func TestUpdateLinkRules(t *testing.T) {
	type want struct {
		reason string // "" means ready
		seq    uint64
		bid    string
	}
	for name, tc := range map[string]struct {
		updates []Event
		want    want
	}{
		"contained before the bridge":      {[]Event{ev(KindUpdate, 95, 100, "9")}, want{"", 100, "1"}},
		"bridge":                           {[]Event{ev(KindUpdate, 98, 103, "2")}, want{"", 103, "2"}},
		"gap before the bridge":            {[]Event{ev(KindUpdate, 101, 103, "2")}, want{l2.CauseGap, 100, ""}},
		"reset before the bridge":          {[]Event{ev(KindUpdate, 0, 5, "2")}, want{l2.CauseReset, 100, ""}},
		"link after the bridge":            {[]Event{ev(KindUpdate, 98, 103, "2"), ev(KindUpdate, 103, 104, "3")}, want{"", 104, "3"}},
		"duplicate after the bridge":       {[]Event{ev(KindUpdate, 98, 103, "2"), ev(KindUpdate, 98, 103, "7")}, want{"", 103, "2"}},
		"gap after the bridge":             {[]Event{ev(KindUpdate, 98, 103, "2"), ev(KindUpdate, 104, 105, "3")}, want{l2.CauseGap, 103, ""}},
		"pseq 0 reset after the bridge":    {[]Event{ev(KindUpdate, 98, 103, "2"), ev(KindUpdate, 0, 3, "3")}, want{l2.CauseReset, 103, ""}},
		"linked seq that does not advance": {[]Event{ev(KindUpdate, 98, 103, "2"), ev(KindUpdate, 103, 103, "3")}, want{l2.CauseReset, 103, ""}},
		"invalid book drops updates":       {[]Event{ev(KindUpdate, 101, 103, "2"), ev(KindUpdate, 103, 104, "3")}, want{l2.CauseGap, 100, ""}},
	} {
		b := New(testConfig())
		if err := b.Apply(ev(KindSnapshot, 0, 100, "1")); err != nil {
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

func TestSupersededSnapshotIsIgnored(t *testing.T) {
	b := New(testConfig())
	fresh := ev(KindSnapshot, 0, 100, "1")
	if err := b.Apply(fresh); err != nil {
		t.Fatal(err)
	}
	older := ev(KindSnapshot, 0, 200, "5") // newer seq, older venue time
	older.EventMS = fresh.EventMS - 1
	repeat := fresh
	repeat.ReceivedAtMS++
	for _, s := range []Event{older, repeat} {
		if err := b.Apply(s); err != nil {
			t.Fatal(err)
		}
		if b.Version() != 1 || b.lastSeq != 100 {
			t.Fatalf("superseded snapshot applied: version %d seq %d", b.Version(), b.lastSeq)
		}
	}
}

func TestSymbolMismatchInvalidates(t *testing.T) {
	b := New(testConfig())
	if err := b.Apply(ev(KindSnapshot, 0, 100, "1")); err != nil {
		t.Fatal(err)
	}
	u := ev(KindUpdate, 98, 103, "2")
	u.Symbol = "ETHUSDT"
	if err := b.Apply(u); err == nil || b.State().Reason != book.ReasonInvalidBook {
		t.Fatalf("foreign symbol: %v reason %q", err, b.State().Reason)
	}
}

func TestRestoreRejectsInconsistentLink(t *testing.T) {
	b := New(testConfig())
	if err := b.Apply(ev(KindSnapshot, 0, 100, "1")); err != nil {
		t.Fatal(err)
	}
	s := b.Save()
	s.HasSeq = false
	if _, err := Restore(s); err == nil {
		t.Fatal("snapshotted book without a sequence restored")
	}
	s = New(testConfig()).Save()
	s.Bridged = true
	if _, err := Restore(s); err == nil {
		t.Fatal("bridged book without a sequence restored")
	}
}
