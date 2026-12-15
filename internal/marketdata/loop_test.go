package marketdata

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/marketmetrics"
)

// TestLoopArchivesWhatItPublishes runs a real loop on a synthetic feed and
// checks that replaying the archive reproduces every published state and
// every per-second sample.
func TestLoopArchivesWhatItPublishes(t *testing.T) {
	store := archive.NewMemStore()
	market := archive.Market{Exchange: "binance", Instrument: "BTC/USDT"}
	feed, err := synthetic.New(synthetic.Config{Venue: "binance", Seed: 9, Rate: 200,
		Reconnect: synthetic.Dur{Duration: 700 * time.Millisecond}, SyncFor: synthetic.Dur{Duration: 400 * time.Millisecond},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var published []book.State
	var samples []marketmetrics.Sample
	l := &Loop{
		Market: market, Subject: "book.state.v1.x", Feed: feed,
		Reducer: archive.NewBinanceReducer(book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: feed.Epoch(), MaxAgeMS: 2000})),
		Writer:  archive.NewWriter(archive.WriterConfig{Store: store, Market: market, SegmentDuration: 300 * time.Millisecond}),
		Publish: func(_ string, data []byte) error {
			var st book.State
			if err := json.Unmarshal(data, &st); err != nil {
				return err
			}
			mu.Lock()
			published = append(published, st)
			mu.Unlock()
			return nil
		},
		Offer: func(s marketmetrics.Sample) { mu.Lock(); samples = append(samples, s); mu.Unlock() },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); l.Writer.Run(ctx, 2*time.Second) }()
	if err := l.Run(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if l.Rejected() != 0 || len(published) < 100 || len(samples) < 1 {
		t.Fatalf("rejected %d, published %d, samples %d", l.Rejected(), len(published), len(samples))
	}
	if st := l.Writer.Status(); st.Written < 5 || st.Failed+st.Dropped != 0 {
		t.Fatalf("archive status: %+v", st)
	}
	// Every published ready state is reproduced by replay at its receive
	// time (an invalid state keeps the last applied record's time, so it
	// has no receive time of its own).
	compared := 0
	for i, want := range published {
		if want.Quality != book.QualityReady || (i+1 < len(published) && published[i+1].ReceivedAtMS == want.ReceivedAtMS) {
			continue
		}
		compared++
		res, err := archive.Replay(context.Background(), store, formats.Registry(), market, want.ReceivedAtMS, want.ReceivedAtMS)
		if err != nil || !res.Exact || !reflect.DeepEqual(*res.State, want) {
			t.Fatalf("state %d at %d not reproduced: err=%v res=%+v", i, want.ReceivedAtMS, err, res)
		}
	}
	if compared < 100 {
		t.Fatalf("only %d ready states compared", compared)
	}
	for _, s := range samples {
		res, err := archive.Replay(context.Background(), store, formats.Registry(), market, s.AtMS, s.AtMS)
		if err != nil || !res.Exact {
			t.Fatalf("sample at %d: %v %+v", s.AtMS, err, res)
		}
		var st book.State
		if res.Ready {
			st = *res.State
		}
		if want := marketmetrics.NewSample("binance", "BTC/USDT", s.AtMS, res.Ready, st); want != s {
			t.Fatalf("sample at %d differs from replay:\n got  %+v\n want %+v", s.AtMS, s, want)
		}
	}
}

// TestQuietBookIsReannouncedUnchanged checks that a book with no new
// records is republished byte for byte, original timestamps and
// book_version included, once per period, and that 0 disables it.
func TestQuietBookIsReannouncedUnchanged(t *testing.T) {
	snapshot := []byte(`{"kind":"snapshot","epoch":"e1","lastUpdateId":100,"E":1005,"bids":[["90","2"]],"asks":[["100","1"]],"receivedAtMs":1006}`)
	for _, every := range []time.Duration{time.Second, 0} {
		market := archive.Market{Exchange: "binance", Instrument: "BTC/USDT"}
		now := int64(10_000)
		var sent [][]byte
		l := &Loop{
			Market: market, Subject: "book.state.v1.x", NowMS: func() int64 { return now },
			Reducer:    archive.NewBinanceReducer(book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: "e1", MaxAgeMS: 2000})),
			Writer:     archive.NewWriter(archive.WriterConfig{Store: archive.NewMemStore(), Market: market, NowMS: func() int64 { return now }}),
			Reannounce: every,
			Publish:    func(_ string, data []byte) error { sent = append(sent, data); return nil },
		}
		l.Logger = slog.New(slog.DiscardHandler)
		l.Writer.Start(l.Reducer.Save())
		l.handle(snapshot)
		for _, step := range []int64{999, 1, 500, 500} { // re-announces at +1000 and +2000
			now += step
			l.reannounce()
		}
		want := 3
		if every == 0 {
			want = 1
		}
		if len(sent) != want || l.Published() != 1 || l.Reannounced() != int64(want-1) {
			t.Fatalf("every %v: %d sends, %d published, %d re-announced; want %d sends", every, len(sent), l.Published(), l.Reannounced(), want)
		}
		for i, data := range sent {
			if string(data) != string(sent[0]) {
				t.Fatalf("every %v: send %d differs from the original:\n%s\n%s", every, i, data, sent[0])
			}
		}
	}
}
