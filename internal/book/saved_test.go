package book

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"
)

// randomStream builds a Binance-style stream with every disposition the
// reducer knows: bridging and contiguous deltas, duplicates, holes,
// interrupts, epoch switches and deltas buffered while syncing.
func randomStream(r *rand.Rand, n int) []Event {
	var events []Event
	epoch := "e0"
	epochN := 0
	seq := uint64(100)
	at := int64(1000)
	level := func() []string {
		return []string{fmt.Sprintf("%d.%02d", 90+r.IntN(20), r.IntN(100)), fmt.Sprintf("%d", r.IntN(4))}
	}
	pos := func() []string {
		l := level()
		if l[1] == "0" {
			l[1] = "1"
		}
		return l
	}
	snapshot := func() {
		at++
		events = append(events, Event{Kind: KindSnapshot, Epoch: epoch, LastUpdateID: seq, E: at - 1,
			Bids: [][]string{pos(), pos()}, Asks: [][]string{pos(), pos()}, ReceivedAtMS: at})
	}
	snapshot()
	for len(events) < n {
		at += int64(1 + r.IntN(3))
		switch k := r.IntN(100); {
		case k < 70:
			width := uint64(1 + r.IntN(3))
			events = append(events, Event{Kind: KindDelta, Epoch: epoch, U: seq + 1, UEnd: seq + width, E: at - 1,
				B: [][]string{level()}, A: [][]string{level()}, ReceivedAtMS: at})
			seq += width
		case k < 76: // duplicate of an applied range
			events = append(events, Event{Kind: KindDelta, Epoch: epoch, U: seq - 1, UEnd: seq, E: at - 1,
				B: [][]string{level()}, A: [][]string{}, ReceivedAtMS: at})
		case k < 82: // hole, then a fresh snapshot later
			seq += 5
			events = append(events, Event{Kind: KindDelta, Epoch: epoch, U: seq + 1, UEnd: seq + 1, E: at - 1,
				B: [][]string{level()}, A: [][]string{}, ReceivedAtMS: at})
			seq++
		case k < 88:
			snapshot()
		case k < 93:
			events = append(events, Event{Kind: KindInterrupt, Epoch: epoch, Reason: "interrupt", ReceivedAtMS: at})
		default:
			epochN++
			epoch = fmt.Sprintf("e%d", epochN)
			events = append(events, Event{Kind: KindEpoch, Reason: epoch, ReceivedAtMS: at})
			for range r.IntN(4) { // buffered before the new snapshot
				at++
				events = append(events, Event{Kind: KindDelta, Epoch: epoch, U: seq + 1, UEnd: seq + 1, E: at - 1,
					B: [][]string{level()}, A: [][]string{}, ReceivedAtMS: at})
				seq++
			}
		}
	}
	return events
}

type observed struct {
	State  string
	Ready  bool
	Reason string
}

func observe(t *testing.T, b *Book, nowMS int64) observed {
	t.Helper()
	raw, err := json.Marshal(b.State())
	if err != nil {
		t.Fatal(err)
	}
	ready, reason := b.Readiness(nowMS)
	return observed{State: string(raw), Ready: ready, Reason: reason}
}

func TestSaveRestoreContinuesIdentically(t *testing.T) {
	for seed := range uint64(25) {
		r := rand.New(rand.NewPCG(seed, 7))
		events := randomStream(r, 120)
		cfg := Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: "e0", MaxAgeMS: 5, BufferLimit: 8}

		reference := New(cfg)
		var want []observed
		var saves []Saved
		for _, e := range events {
			saves = append(saves, reference.Save())
			_ = reference.Apply(e) // rejected events leave the book unchanged in both runs
			want = append(want, observe(t, reference, e.ReceivedAtMS+3))
		}

		for cut, saved := range saves {
			raw, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Saved
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			restored, err := Restore(decoded)
			if err != nil {
				t.Fatalf("seed %d cut %d: restore: %v", seed, cut, err)
			}
			for i := cut; i < len(events); i++ {
				_ = restored.Apply(events[i])
				if got := observe(t, restored, events[i].ReceivedAtMS+3); got != want[i] {
					t.Fatalf("seed %d cut %d event %d:\n got  %+v\n want %+v", seed, cut, i, got, want[i])
				}
			}
			if !reflect.DeepEqual(restored.Save(), reference.Save()) {
				t.Fatalf("seed %d cut %d: final saved state differs", seed, cut)
			}
		}
	}
}

func TestSaveCoversBufferedAndRetiredState(t *testing.T) {
	b := New(Config{Epoch: "a", MaxAgeMS: 100})
	if err := b.NewEpoch("b"); err != nil {
		t.Fatal(err)
	}
	d := Delta{Epoch: "b", StartSeq: 5, EndSeq: 6, EventTimeMS: 10, Bids: []Level{{Price: "1.5", Quantity: "2"}}}
	if err := b.ApplyDelta(d, 11); err != nil {
		t.Fatal(err)
	}
	s := b.Save()
	if len(s.Buffer) != 1 || len(s.RetiredEpochs) != 1 || s.InvalidCause != "epoch_change" {
		t.Fatalf("saved state misses reducer fields: %+v", s)
	}
	restored, err := Restore(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.NewEpoch("a"); err == nil {
		t.Fatal("a retired epoch became reusable after restore")
	}
}

func TestRestoreRejectsDamagedState(t *testing.T) {
	good := New(Config{Epoch: "a", MaxAgeMS: 100}).Save()
	cases := map[string]func(*Saved){
		"version":       func(s *Saved) { s.BookVersion = 0 },
		"level":         func(s *Saved) { s.Bids = []Level{{Price: "x", Quantity: "1"}} },
		"zero quantity": func(s *Saved) { s.Asks = []Level{{Price: "1", Quantity: "0"}} },
		"repeat":        func(s *Saved) { s.Bids = []Level{{Price: "1.0", Quantity: "1"}, {Price: "1", Quantity: "2"}} },
		"buffer limit":  func(s *Saved) { s.Buffer = make([]SavedDelta, s.Config.BufferLimit+1) },
		"defaults":      func(s *Saved) { s.Config.BufferLimit = 0 },
	}
	for name, damage := range cases {
		s := good
		damage(&s)
		if _, err := Restore(s); err == nil {
			t.Errorf("%s: damaged state restored", name)
		}
	}
}
