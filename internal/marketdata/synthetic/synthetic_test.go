package synthetic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
)

// TestReducerMatchesTheTrueBook drives each format's real reducer with
// the generated stream and checks it against the generator's independent
// true book at every control line: readiness, and every level when the
// book is sampled.
func TestReducerMatchesTheTrueBook(t *testing.T) {
	// Several seeds and duplicate periods: one fixed schedule hid a
	// duplicate replayed right after a recovery snapshot.
	for _, format := range Formats() {
		t.Run(format, func(t *testing.T) {
			for seed := uint64(1); seed <= 4; seed++ {
				for _, dup := range []int{2, 3, 7, 13} {
					matchTrueBook(t, format, seed, dup, Config{})
				}
			}
			// A load feed replaces much of its book when its turn starts.
			matchTrueBook(t, format, 1, -1, Config{BandTicks: 3, QuantityScale: 10,
				Opportunity: &Opportunity{Assets: 2, Open: 1, RotateEvery: Dur{4 * time.Second}, ShiftTicks: 30}})
		})
	}
}

// matchTrueBook takes the optional load fields from load.
func matchTrueBook(t *testing.T, format string, seed uint64, dup int, load Config) {
	t.Helper()
	clock := time.UnixMilli(1_000_000)
	var control bytes.Buffer
	symbol := ""
	if format != FormatBinanceDepth {
		symbol = "BTCUSDT"
	}
	f, err := New(Config{
		Venue: "v", Format: format, Symbol: symbol, Seed: seed, Rate: 20, TickCents: 10,
		Reconnect: Dur{3 * time.Second}, SyncFor: Dur{1500 * time.Millisecond}, Gap: Dur{1100 * time.Millisecond}, Duplicate: dup,
		BandTicks: load.BandTicks, QuantityScale: load.QuantityScale, Opportunity: load.Opportunity,
	}, &control, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	var r archive.Reducer
	if format == FormatBinanceDepth {
		r = archive.NewBinanceReducer(book.New(book.Config{Venue: "v", Instrument: "BTC/USDT", Epoch: f.epoch, MaxAgeMS: 2000}))
	} else {
		r, err = formats.NewReducer(format, l2.Config{Venue: "v", Symbol: symbol, Instrument: "BTC/USDT", Epoch: f.epoch, MaxAgeMS: 2000})
		if err != nil {
			t.Fatal(err)
		}
	}

	apply := func(line []byte) {
		rec, err := r.Decode(line)
		if err == nil {
			err = r.Apply(rec)
		}
		if err != nil {
			t.Fatalf("seed %d dup %d: reducer rejected a generated line: %v\n%s", seed, dup, err, line)
		}
		if err := f.writeControl(); err != nil {
			t.Fatal(err)
		}
	}
	f.schedule(clock)
	apply(f.Snapshot())
	var seen = map[string]int{}
	var states []book.State
	var ready []bool
	for range 600 {
		clock = clock.Add(50 * time.Millisecond)
		for _, line := range f.Step() {
			apply(line)
			states = append(states, r.State())
			ok, _ := r.Readiness(f.lastAt)
			ready = append(ready, ok)
		}
	}
	if err := f.flush(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(&control)
	i := -1 // the opening snapshot has no recorded state
	for sc.Scan() {
		var c Control
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if i >= 0 {
			if got := map[bool]string{true: "ready", false: "invalid"}[ready[i]]; got != c.Expect {
				t.Fatalf("seed %d dup %d: control %d at %d expects %s, reducer is %s", seed, dup, i, c.AtMS, c.Expect, got)
			}
			if c.Bids != nil && (!sameLevels(states[i].Bids, c.Bids) || !sameLevels(states[i].Asks, c.Asks)) {
				t.Fatalf("seed %d dup %d: control %d at %d: book differs from the true book", seed, dup, i, c.AtMS)
			}
		}
		seen[c.Expect]++
		if c.Deleted {
			seen["deleted"]++
		}
		if c.Bids != nil {
			seen["sampled"]++
		}
		i++
	}
	for _, k := range []string{"ready", "invalid", "deleted", "sampled"} {
		if seen[k] == 0 {
			t.Fatalf("seed %d dup %d: stream never produced %q: %v", seed, dup, k, seen)
		}
	}
}

func TestUnknownFormatIsRefused(t *testing.T) {
	if _, err := New(Config{Format: "nope-v1"}, nil, nil); err == nil {
		t.Fatal("unknown format accepted")
	}
	if _, err := New(Config{Format: FormatOKX}, nil, nil); err == nil {
		t.Fatal("native format without a symbol accepted")
	}
}

func sameLevels(got []book.Level, want [][2]string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].Price != want[i][0] || got[i].Quantity != want[i][1] {
			return false
		}
	}
	return true
}

// TestEpochStaysBoundedAcrossReconnects guards against epoch ids that grow
// with every reconnect: the book keeps every retired id and the archive
// writes them into each checkpoint, so growth would eventually make
// segments too large to replay.
func TestEpochStaysBoundedAcrossReconnects(t *testing.T) {
	clock := time.UnixMilli(1_000_000)
	f, err := New(Config{
		Venue: "binance", Seed: 1, Rate: 20,
		Reconnect: Dur{time.Second}, SyncFor: Dur{100 * time.Millisecond},
	}, nil, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	f.schedule(clock)
	first := len(f.Epoch())
	seen := map[string]bool{f.Epoch(): true}
	for f.epochN < 1_000 {
		clock = clock.Add(100 * time.Millisecond)
		f.Step()
		seen[f.Epoch()] = true
	}
	if got := len(f.Epoch()); got > first+len("-r1000") {
		t.Fatalf("epoch id grew to %d bytes after %d reconnects", got, f.epochN)
	}
	if len(seen) != 1_001 {
		t.Fatalf("reconnects produced %d distinct epochs, want 1001", len(seen))
	}
}
