package l2

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mioxin/arb-info/internal/book"
)

func cfg() Config {
	return Config{Venue: "v", Symbol: "S", Instrument: "BTC/USDT", BaseAssetID: "b", QuoteAssetID: "q",
		CatalogVersion: 1, Epoch: "e1", MaxAgeMS: 500}
}

func lv(p, q string) book.Level { return book.Level{Price: p, Quantity: q} }

func TestDecodeLineCapsTheLineSize(t *testing.T) {
	line := append([]byte(`{"receivedAtMs":1}`), bytes.Repeat([]byte(" "), maxLineBytes)...)
	var w Envelope
	if err := DecodeLine(line[:maxLineBytes], &w); err != nil {
		t.Fatalf("line at the cap: %v", err)
	}
	if err := DecodeLine(line[:maxLineBytes+1], &w); err == nil {
		t.Fatal("line over the cap accepted")
	}
}

func TestLevelsValidatesWireEntries(t *testing.T) {
	if got, err := Levels([][]string{{"100.50", "1"}, {"99", "0"}}, "bids", 2, false); err != nil || len(got) != 2 {
		t.Fatalf("valid update entries: %v %v", got, err)
	}
	for name, tc := range map[string]struct {
		e        [][]string
		snapshot bool
	}{
		"width":            {[][]string{{"1", "1", "0"}}, false},
		"exponent":         {[][]string{{"1e2", "1"}}, false},
		"leading zero":     {[][]string{{"01", "1"}}, false},
		"negative":         {[][]string{{"-1", "1"}}, false},
		"zero price":       {[][]string{{"0.0", "1"}}, false},
		"zero on snapshot": {[][]string{{"1", "0"}}, true},
		"repeated price":   {[][]string{{"1.5", "1"}, {"1.50", "2"}}, false},
	} {
		if _, err := Levels(tc.e, "bids", 2, tc.snapshot); err == nil {
			t.Errorf("%s: accepted %v", name, tc.e)
		}
	}
}

func TestCheckClock(t *testing.T) {
	for _, tc := range []struct {
		event, received int64
		ok              bool
	}{
		{100, 100, true}, {100, 150, true},
		{0, 100, false}, {101, 100, false}, {100, -1, false},
		{MaxCounter + 1, MaxCounter + 1, false},
	} {
		if err := CheckClock(tc.event, tc.received); (err == nil) != tc.ok {
			t.Errorf("CheckClock(%d, %d) = %v, want ok=%v", tc.event, tc.received, err, tc.ok)
		}
	}
}

func TestCompareDecOrdersCanonicalPrices(t *testing.T) {
	sorted := []string{"0.05", "0.5", "0.51", "9.99", "10", "10.001", "100"}
	shuffled := slices.Clone(sorted)
	slices.Reverse(shuffled)
	slices.SortFunc(shuffled, compareDec)
	if !slices.Equal(shuffled, sorted) {
		t.Fatalf("sorted %v, want %v", shuffled, sorted)
	}
}

func TestReadinessBoundaries(t *testing.T) {
	b := New(cfg())
	if ok, why := b.Readiness(0); ok || why != book.ReasonSyncing {
		t.Fatalf("new book: %v %s", ok, why)
	}
	b.Replace([]book.Level{lv("100", "1")}, nil, 1000, 1005)
	if ok, why := b.Readiness(1000); ok || why != book.ReasonEmptySide {
		t.Fatalf("one side: %v %s", ok, why)
	}
	b.Replace([]book.Level{lv("100", "1")}, []book.Level{lv("101", "1")}, 1000, 1005)
	for now, want := range map[int64]string{999: book.ReasonFutureClock, 1000: "", 1500: "", 1501: book.ReasonStaleBook} {
		if ok, why := b.Readiness(now); ok != (want == "") || why != want {
			t.Errorf("Readiness(%d) = %v %q, want %q", now, ok, why, want)
		}
	}
	b.Invalidate(CauseGap, 1100)
	b.Invalidate(CauseReset, 1200)
	if ok, why := b.Readiness(1100); ok || why != book.ReasonInvalidBook || b.State(nil).Reason != CauseGap || b.Version() != 3 {
		t.Fatalf("invalid book: %v %s reason=%s version=%d", ok, why, b.State(nil).Reason, b.Version())
	}
}

func TestEpochOwnership(t *testing.T) {
	b := New(cfg())
	if skip, err := b.Owned(""); skip || err != nil {
		t.Fatalf("unlabelled frame before any switch: %v %v", skip, err)
	}
	if err := b.NewEpoch("e1", 10); err == nil {
		t.Fatal("switch to the current epoch accepted")
	}
	if err := b.NewEpoch("e2", 10); err != nil {
		t.Fatal(err)
	}
	if err := b.NewEpoch("e1", 11); err == nil {
		t.Fatal("switch back to a retired epoch accepted")
	}
	for epoch, want := range map[string]struct{ skip, err bool }{
		"": {false, true}, "e1": {true, false}, "e2": {false, false}, "e9": {false, true},
	} {
		skip, err := b.Owned(epoch)
		if skip != want.skip || (err != nil) != want.err {
			t.Errorf("Owned(%q) = %v %v, want skip=%v err=%v", epoch, skip, err, want.skip, want.err)
		}
	}
}

func TestRestoreRejectsDamagedCheckpoints(t *testing.T) {
	b := New(cfg())
	b.Replace([]book.Level{lv("100", "1")}, []book.Level{lv("101", "1")}, 1000, 1005)
	if err := b.NewEpoch("e2", 1100); err != nil {
		t.Fatal(err)
	}
	b.Replace([]book.Level{lv("100", "2")}, []book.Level{lv("101", "2")}, 1200, 1205)
	good := b.Save()
	if r, err := Restore(good); err != nil || !jsonEqual(t, r.Save(), good) {
		t.Fatalf("round trip: %v", err)
	}
	for name, damage := range map[string]func(*Saved){
		"negative version":       func(s *Saved) { s.BookVersion = -1 },
		"clock beyond counter":   func(s *Saved) { s.LastEventMS = MaxCounter + 1 },
		"missing venue":          func(s *Saved) { s.Config.Venue = "" },
		"missing mode default":   func(s *Saved) { s.Config.Mode = "" },
		"zero size level":        func(s *Saved) { s.Bids = []book.Level{lv("100", "0")} },
		"repeated price":         func(s *Saved) { s.Asks = []book.Level{lv("101", "1"), lv("101.0", "2")} },
		"malformed price":        func(s *Saved) { s.Asks = []book.Level{lv("1e2", "1")} },
		"levels before snapshot": func(s *Saved) { s.Snapshotted = false },
		"current epoch retired":  func(s *Saved) { s.RetiredEpochs = append(s.RetiredEpochs, s.Config.Epoch) },
	} {
		s := b.Save()
		damage(&s)
		if _, err := Restore(s); err == nil {
			t.Errorf("%s: damaged checkpoint restored", name)
		}
	}
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return string(x) == string(y)
}
