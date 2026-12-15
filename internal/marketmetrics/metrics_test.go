package marketmetrics

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

func TestSampleIsEmptyUnlessReady(t *testing.T) {
	st := book.State{
		Bids: []book.Level{{Price: "99", Quantity: "2"}, {Price: "98", Quantity: "1"}},
		Asks: []book.Level{{Price: "101", Quantity: "1"}},
	}
	s := NewSample("binance", "BTC/USDT", 1000, true, st)
	if !s.Ready || s.BestBid != 99 || s.BestAsk != 101 || s.DepthBid != 99*2+98 || s.SpreadBps != 200 {
		t.Fatalf("ready sample: %+v", s)
	}
	if s := NewSample("binance", "BTC/USDT", 1000, false, st); s.Ready || s.BestBid != 0 {
		t.Fatalf("stale sample carries prices: %+v", s)
	}
}

func TestFormatEmitsPricesOnlyForReadySeconds(t *testing.T) {
	out := string(Format([]Sample{
		{Exchange: "binance", Instrument: "BTC/USDT", AtMS: 2000, Ready: true, BestBid: 99, BestAsk: 101},
		{Exchange: "binance", Instrument: "BTC/USDT", AtMS: 3000},
	}, []Counter{{Name: "arb_x_total", Labels: map[string]string{"result": "written"}, Value: 3}}, 3500))
	for _, want := range []string{
		`arb_l2_ready{exchange="binance",instrument="BTC/USDT"} 1 2000`,
		`arb_l2_best_bid{exchange="binance",instrument="BTC/USDT"} 99 2000`,
		`arb_l2_ready{exchange="binance",instrument="BTC/USDT"} 0 3000`,
		`arb_x_total{result="written"} 3 3500`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if strings.Count(out, "arb_l2_best_bid") != 1 {
		t.Fatalf("prices emitted for a stale second:\n%s", out)
	}
}

func TestAggregatorPushesAndNeverBlocks(t *testing.T) {
	got := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer srv.Close()
	a := NewAggregator(srv.URL, nil, nil)
	for range cap(a.samples) + 10 {
		a.Offer(Sample{Exchange: "binance", Instrument: "BTC/USDT", AtMS: 1000})
	}
	if a.Dropped() != 10 {
		t.Fatalf("dropped %d, want 10", a.Dropped())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx, 20*time.Millisecond); close(done) }()
	select {
	case body := <-got:
		if !strings.Contains(body, "arb_l2_ready") {
			t.Fatalf("push body: %s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no push")
	}
	cancel()
	<-done
}
