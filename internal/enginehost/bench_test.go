package enginehost

import (
	"fmt"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/topology"
)

type discard struct{}

func (discard) Publish(engine.Mutation, string) error { return nil }

// BenchmarkApply is the engine's hot path: one new book state goes through
// the input and the engines of the demo topology (two venues, three views),
// with 50 levels per side.
func BenchmarkApply(b *testing.B) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		b.Fatal(err)
	}
	now := int64(10_000)
	instances, err := topo.Instances("ep", func() int64 { return now })
	if err != nil {
		b.Fatal(err)
	}
	h, err := New(Config{Instances: instances, Sink: discard{}, Sweep: time.Hour})
	if err != nil {
		b.Fatal(err)
	}
	state := func(venue string, mid int) book.State {
		st := bookState(venue, now, "1", "1")
		st.Bids, st.Asks = nil, nil
		for i := range 50 {
			st.Bids = append(st.Bids, book.Level{Price: fmt.Sprint(mid - 1 - i), Quantity: "1"})
			st.Asks = append(st.Asks, book.Level{Price: fmt.Sprint(mid + 1 + i), Quantity: "1"})
		}
		return st
	}
	states := []book.State{state("binance", 1000), state("bybit", 1030)}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		now++
		st := states[i%2]
		source := now
		st.BookVersion, st.SourceTimeMS, st.ReceivedAtMS = now, &source, now
		h.Book(st)
		<-h.input.ready
		st, _ = h.input.take()
		h.apply(st)
	}
}
