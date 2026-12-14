// Package marketmetrics turns per-second book samples into numeric series
// and pushes them to VictoriaMetrics. Samples are taken by the market loop
// on the record clock; aggregation, formatting and I/O happen here, off the
// live calculation path. Labels are bounded to exchange and instrument.
package marketmetrics

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

// DepthLevels is how many levels per side count toward the depth series.
const DepthLevels = 10

// Series names; every one carries only the exchange and instrument labels.
const (
	SeriesReady     = "arb_l2_ready"
	SeriesBestBid   = "arb_l2_best_bid"
	SeriesBestAsk   = "arb_l2_best_ask"
	SeriesSpreadBps = "arb_l2_spread_bps"
	SeriesDepthBid  = "arb_l2_depth_bid_quote"
	SeriesDepthAsk  = "arb_l2_depth_ask_quote"
)

// Sample is one market's book at a whole second. Prices are present only
// when the book was ready at that second.
type Sample struct {
	Exchange   string
	Instrument string
	AtMS       int64
	Ready      bool
	BestBid    float64
	BestAsk    float64
	SpreadBps  float64
	DepthBid   float64
	DepthAsk   float64
}

// NewSample summarizes a book state. ready is the book's readiness at atMS.
func NewSample(exchange, instrument string, atMS int64, ready bool, st book.State) Sample {
	s := Sample{Exchange: exchange, Instrument: instrument, AtMS: atMS}
	if !ready || len(st.Bids) == 0 || len(st.Asks) == 0 {
		return s
	}
	bid, errB := strconv.ParseFloat(st.Bids[0].Price, 64)
	ask, errA := strconv.ParseFloat(st.Asks[0].Price, 64)
	if errB != nil || errA != nil {
		return s
	}
	s.Ready = true
	s.BestBid, s.BestAsk = bid, ask
	s.SpreadBps = (ask - bid) / ((ask + bid) / 2) * 10_000
	s.DepthBid = notional(st.Bids)
	s.DepthAsk = notional(st.Asks)
	return s
}

func notional(levels []book.Level) float64 {
	var sum float64
	for _, l := range levels[:min(DepthLevels, len(levels))] {
		p, _ := strconv.ParseFloat(l.Price, 64)
		q, _ := strconv.ParseFloat(l.Quantity, 64)
		sum += p * q
	}
	return sum
}

// Counter is a cumulative value pushed with the samples, such as archive
// segment results; Labels must be bounded.
type Counter struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// Aggregator buffers samples from the market loops and pushes them once
// a second. Offer never blocks; a full buffer drops the sample and counts.
type Aggregator struct {
	url      string
	client   *http.Client
	samples  chan Sample
	counters func() []Counter
	logger   *slog.Logger
	dropped  atomic.Int64
	failed   atomic.Int64
}

// NewAggregator posts to baseURL's /api/v1/import/prometheus. counters,
// when set, is read at every flush.
func NewAggregator(baseURL string, counters func() []Counter, logger *slog.Logger) *Aggregator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Aggregator{
		url:      strings.TrimRight(baseURL, "/") + "/api/v1/import/prometheus",
		client:   &http.Client{Timeout: 2 * time.Second},
		samples:  make(chan Sample, 4096),
		counters: counters,
		logger:   logger,
	}
}

// Offer hands a sample over without blocking.
func (a *Aggregator) Offer(s Sample) {
	select {
	case a.samples <- s:
	default:
		a.dropped.Add(1)
	}
}

// Dropped and Failed report lost samples and failed pushes.
func (a *Aggregator) Dropped() int64 { return a.dropped.Load() }
func (a *Aggregator) Failed() int64  { return a.failed.Load() }

// Run flushes every interval until ctx ends, then flushes once more.
func (a *Aggregator) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	var batch []Sample
	for {
		select {
		case s := <-a.samples:
			batch = append(batch, s)
		case <-t.C:
			a.flush(ctx, batch)
			batch = batch[:0]
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		drain:
			for {
				select {
				case s := <-a.samples:
					batch = append(batch, s)
				default:
					break drain
				}
			}
			a.flush(flushCtx, batch)
			cancel()
			return
		}
	}
}

func (a *Aggregator) flush(ctx context.Context, batch []Sample) {
	body := Format(batch, a.counterValues(), time.Now().UnixMilli())
	if len(body) == 0 {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
	if err == nil {
		var resp *http.Response
		resp, err = a.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode/100 != 2 {
				err = fmt.Errorf("status %d", resp.StatusCode)
			}
		}
	}
	if err != nil {
		// The batch is dropped: nothing accumulates while the store is down.
		a.failed.Add(1)
		a.logger.Warn("metric push failed", "samples", len(batch), "error", err)
	}
}

func (a *Aggregator) counterValues() []Counter {
	out := []Counter{{Name: "arb_metric_samples_dropped_total", Value: float64(a.dropped.Load())}}
	if a.counters != nil {
		out = append(out, a.counters()...)
	}
	return out
}

// Format renders samples and counters as Prometheus exposition lines with
// millisecond timestamps; counters are stamped nowMS.
func Format(samples []Sample, counters []Counter, nowMS int64) []byte {
	var b bytes.Buffer
	line := func(name string, labels map[string]string, v float64, ms int64) {
		b.WriteString(name)
		if len(labels) > 0 {
			keys := make([]string, 0, len(labels))
			for k := range labels {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteByte('{')
			for i, k := range keys {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, "%s=%s", k, strconv.Quote(labels[k]))
			}
			b.WriteByte('}')
		}
		fmt.Fprintf(&b, " %s %d\n", strconv.FormatFloat(v, 'g', -1, 64), ms)
	}
	for _, s := range samples {
		l := map[string]string{"exchange": s.Exchange, "instrument": s.Instrument}
		ready := 0.0
		if s.Ready {
			ready = 1
		}
		line(SeriesReady, l, ready, s.AtMS)
		if !s.Ready {
			continue
		}
		line(SeriesBestBid, l, s.BestBid, s.AtMS)
		line(SeriesBestAsk, l, s.BestAsk, s.AtMS)
		line(SeriesSpreadBps, l, s.SpreadBps, s.AtMS)
		line(SeriesDepthBid, l, s.DepthBid, s.AtMS)
		line(SeriesDepthAsk, l, s.DepthAsk, s.AtMS)
	}
	if len(samples) > 0 || len(counters) > 0 {
		for _, c := range counters {
			line(c.Name, c.Labels, c.Value, nowMS)
		}
	}
	return b.Bytes()
}
