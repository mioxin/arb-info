package marketdata

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
)

// BenchmarkHandle is market-data's hot path: one update is decoded, applied
// to a book of 50 levels per side, archived and published.
func BenchmarkHandle(b *testing.B) {
	market := archive.Market{Exchange: "binance", Instrument: "BTC/USDT"}
	at := int64(10_000)
	l := &Loop{
		Market: market, Subject: "book.state.v1.x", NowMS: func() int64 { return at },
		Reducer: archive.NewBinanceReducer(book.New(book.Config{Venue: "binance", Instrument: "BTC/USDT", Epoch: "e1", MaxAgeMS: 2000})),
		Writer: archive.NewWriter(archive.WriterConfig{
			Store: archive.NewMemStore(), Market: market, SegmentDuration: 1000 * time.Hour,
			Logger: slog.New(slog.DiscardHandler), NowMS: func() int64 { return at },
		}),
		Publish: func(string, []byte) error { return nil },
		Logger:  slog.New(slog.DiscardHandler),
	}
	side := func(first, step int) string {
		levels := make([]string, 50)
		for i := range levels {
			levels[i] = fmt.Sprintf(`["%d","1"]`, first+i*step)
		}
		return strings.Join(levels, ",")
	}
	l.Writer.Start(l.Reducer.Save())
	l.handle(fmt.Appendf(nil, `{"kind":"snapshot","epoch":"e1","lastUpdateId":1,"E":%d,"bids":[%s],"asks":[%s],"receivedAtMs":%d}`,
		at, side(999, -1), side(1001, 1), at))
	b.ReportAllocs()
	seq := 1
	for b.Loop() {
		seq++
		at++
		l.handle(fmt.Appendf(nil, `{"kind":"delta","epoch":"e1","U":%d,"u":%d,"E":%d,"b":[["990","%d"]],"a":[["1010","%d"]],"receivedAtMs":%d}`,
			seq, seq, at, seq%9+1, seq%7+1, at))
	}
	if l.Rejected() != 0 || l.Published() != int64(seq) {
		b.Fatalf("rejected %d, published %d of %d", l.Rejected(), l.Published(), seq)
	}
}
