package main

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/mioxin/arb-info/internal/book"
)

// feeder publishes wall-clock synthetic books for synthetic:BTC on both
// venues. While the spread is open Binance asks are below Bybit bids, so
// every view of the demo topology holds a buy-Binance sell-Bybit signal;
// closing the spread withdraws them.
type feeder struct {
	nc      *nats.Conn
	open    atomic.Bool
	version atomic.Int64
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newFeeder(nc *nats.Conn) *feeder {
	f := &feeder{nc: nc}
	f.open.Store(true)
	return f
}

func (f *feeder) start(ctx context.Context) {
	ctx, f.cancel = context.WithCancel(ctx)
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				f.publish()
			}
		}
	}()
}

func (f *feeder) stop() {
	if f.cancel != nil {
		f.cancel()
		f.wg.Wait()
	}
}

func (f *feeder) setSpread(open bool) { f.open.Store(open) }

func (f *feeder) publish() {
	now := time.Now().UnixMilli()
	v := f.version.Add(1)
	bid := "99"
	if f.open.Load() {
		bid = "103"
	}
	for _, st := range []book.State{
		state("binance", v, now, []book.Level{{Price: "98", Quantity: "50"}}, []book.Level{{Price: "100", Quantity: "50"}}),
		state("bybit", v, now, []book.Level{{Price: bid, Quantity: "50"}}, []book.Level{{Price: "104", Quantity: "50"}}),
	} {
		data, err := json.Marshal(st)
		if err != nil {
			log.Fatal(err)
		}
		// Publication fails only while NATS is down; books are re-sent.
		_ = f.nc.Publish("book.state.v1.synthetic_BTC", data)
	}
}

func state(venue string, version, now int64, bids, asks []book.Level) book.State {
	src := now
	return book.State{
		Type: "book.state.v1", Mode: "synthetic", Venue: venue, Instrument: "BTC/USDT",
		BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT", CatalogVersion: 1,
		Epoch: venue + "-qa", BookVersion: version,
		SourceSequence: map[string]string{"u": "1"},
		SourceTimeMS:   &src, ReceivedAtMS: now, Quality: book.QualityReady,
		Bids: bids, Asks: asks,
	}
}
