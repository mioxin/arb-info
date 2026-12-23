package main

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/topology"
)

func TestBusCountsWhatWasPublished(t *testing.T) {
	view := topology.View{PresetVersion: "p", RequestedQuote: "100"}
	b := newBus(view)
	start := time.Unix(1_800_000_000, 0)
	publish := func(m mutation, after time.Duration) {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		b.onMutation(raw, start.Add(after))
	}
	upsertOf := func(revision int64) mutation {
		s := testSignal("a", revision, start)
		return mutation{Type: "signal.upsert.v1", Signal: &s}
	}
	publish(upsertOf(1), -time.Second) // before the window
	b.begin(start)
	publish(upsertOf(2), time.Second)
	publish(upsertOf(5), 2*time.Second)                                                     // 3 and 4 are missing
	publish(mutation{Type: "signal.withdraw.v1", EpisodeID: "a", Revision: 7}, time.Second) // and 6
	views, _ := b.end(start, start.Add(10*time.Second), 1)
	if got := views[view]; got != (published{Upserts: 2, Skipped: 3}) {
		t.Errorf("published %+v, want 2 upserts and 3 missing revisions", got)
	}
	if s, ok := b.start(revision{"a", 5}); !ok || !s.timed || !s.source.Equal(start) {
		t.Errorf("start of revision 5: %+v, %v", s, ok)
	}
	if _, ok := b.start(revision{"a", 4}); ok {
		t.Error("a revision that was never published has a start")
	}
	b.onMutation([]byte("{"), start)
	b.onBook([]byte("{"), start)
	if n, err := b.missed(); n != 2 || err != nil {
		t.Errorf("%d messages missed (%v), want the two that cannot be read", n, err)
	}
}

func TestBusMeasuresCoverage(t *testing.T) {
	b := newBus(topology.View{})
	start := time.Unix(1_800_000_000, 0)
	book := func(venue, quality string, after time.Duration) {
		b.onBook([]byte(`{"venue":"`+venue+`","base_asset_id":"x","quality":"`+quality+`"}`), start.Add(after))
	}
	book("a", "ready", -time.Minute)
	book("b", "ready", -time.Minute)
	book("c", "invalid", -time.Minute)
	if got := b.usable(); got != 2 {
		t.Errorf("%d usable markets, want 2", got)
	}
	b.begin(start)
	book("a", "invalid", 10*time.Second)
	book("a", "invalid", 12*time.Second)
	book("a", "ready", 15*time.Second)                     // 5 s lost
	book("c", "ready", 20*time.Second)                     // 20 s lost
	book("b", "invalid", 90*time.Second)                   // 10 s lost until the end
	_, loss := b.end(start, start.Add(100*time.Second), 4) // the fourth never came: 100 s
	if want := 135.0 / 400; math.Abs(loss-want) > 1e-9 {
		t.Errorf("coverage loss %v, want %v", loss, want)
	}
}
