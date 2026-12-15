package marketdata

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/marketmetrics"
)

// TestLoopArchivesWhatItPublishes runs a real loop on a synthetic feed and
// checks that replaying the archive reproduces every published state and
// every per-second sample.
func TestLoopArchivesWhatItPublishes(t *testing.T) {
	store := archive.NewMemStore()
	market := archive.Market{Exchange: "binance", Instrument: "BTC/USDT"}
	feed := synthetic.New(synthetic.Config{Venue: "binance", Seed: 9, Rate: 200,
		Reconnect: synthetic.Dur{Duration: 700 * time.Millisecond}, SyncFor: synthetic.Dur{Duration: 400 * time.Millisecond},
	}, nil, nil)
	var mu sync.Mutex
	var published []book.State
	var samples []marketmetrics.Sample
	l := &Loop{
		Market: market, Subject: "book.state.v1.x", Feed: feed,
		Book:   book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: feed.Epoch(), MaxAgeMS: 2000}),
		Writer: archive.NewWriter(archive.WriterConfig{Store: store, Market: market, SegmentDuration: 300 * time.Millisecond}),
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
		res, err := archive.Replay(context.Background(), store, market, want.ReceivedAtMS, want.ReceivedAtMS)
		if err != nil || !res.Exact || !reflect.DeepEqual(*res.State, want) {
			t.Fatalf("state %d at %d not reproduced: err=%v res=%+v", i, want.ReceivedAtMS, err, res)
		}
	}
	if compared < 100 {
		t.Fatalf("only %d ready states compared", compared)
	}
	for _, s := range samples {
		res, err := archive.Replay(context.Background(), store, market, s.AtMS, s.AtMS)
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
