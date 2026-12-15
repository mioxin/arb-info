package synthetic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

// TestReducerMatchesTheTrueBook drives the real reducer with the generated
// stream and checks it against the generator's independent true book at
// every control line: readiness, and every level when the book is sampled.
func TestReducerMatchesTheTrueBook(t *testing.T) {
	clock := time.UnixMilli(1_000_000)
	var control bytes.Buffer
	f := New(Config{
		Venue: "binance", Seed: 3, Rate: 20, TickCents: 10,
		Reconnect: Dur{3 * time.Second}, SyncFor: Dur{1500 * time.Millisecond}, Gap: Dur{5 * time.Second}, Duplicate: 7,
	}, &control, func() time.Time { return clock })
	b := book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: f.epoch, MaxAgeMS: 2000})

	apply := func(line []byte) {
		var e book.Event
		if err := json.Unmarshal(line, &e); err != nil {
			t.Fatalf("generated line does not decode: %v\n%s", err, line)
		}
		if err := b.Apply(e); err != nil {
			t.Fatalf("reducer rejected a generated line: %v\n%s", err, line)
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
			states = append(states, b.State())
			r, _ := b.Readiness(f.lastAt)
			ready = append(ready, r)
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
				t.Fatalf("control %d at %d expects %s, reducer is %s", i, c.AtMS, c.Expect, got)
			}
			if c.Bids != nil && (!sameLevels(states[i].Bids, c.Bids) || !sameLevels(states[i].Asks, c.Asks)) {
				t.Fatalf("control %d at %d: book differs from the true book", i, c.AtMS)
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
			t.Fatalf("stream never produced %q: %v", k, seen)
		}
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
	f := New(Config{
		Venue: "binance", Seed: 1, Rate: 20,
		Reconnect: Dur{time.Second}, SyncFor: Dur{100 * time.Millisecond},
	}, nil, func() time.Time { return clock })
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
