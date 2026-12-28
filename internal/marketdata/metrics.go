package marketdata

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/marketmetrics"
	"github.com/mioxin/arb-info/internal/metrics"
)

// collectors reports each market and, when agg is set, the push of the
// per-second series. Whether a book is ready is one of those series
// (marketmetrics.SeriesReady) and is not repeated here.
func collectors(loops []*Loop, agg *marketmetrics.Aggregator) []prometheus.Collector {
	var cs []prometheus.Collector
	for _, l := range loops {
		market := prometheus.Labels{"exchange": l.Market.Exchange, "instrument": l.Market.Instrument}
		cs = append(cs,
			metrics.Gauge("arb_market_last_record_timestamp_seconds", "Receive time of the last accepted record, 0 before the first.", market,
				func() float64 { return metrics.Seconds(l.lastRecordMS.Load()) }),
			metrics.Counter("arb_market_rejected_records_total", "Records that the book refused.", market,
				func() float64 { return float64(l.Rejected()) }),
			metrics.Counter("arb_market_book_states_total", "New book states published to the engines, without repetitions.", market,
				func() float64 { return float64(l.Published()) }),
			metrics.Counter("arb_archive_incomplete_seconds_total", "Market time missing in the archive.", market,
				func() float64 { return metrics.Seconds(l.Writer.Status().IncompleteMS) }),
			metrics.Gauge("arb_archive_last_success_timestamp_seconds", "When the last archive segment was stored, 0 before the first.", market,
				func() float64 { return metrics.Seconds(l.Writer.Status().LastSuccessMS) }),
		)
		for result, value := range map[string]func() int64{
			"written": func() int64 { return l.Writer.Status().Written },
			"failed":  func() int64 { return l.Writer.Status().Failed },
			"dropped": func() int64 { return l.Writer.Status().Dropped },
		} {
			cs = append(cs, metrics.Counter("arb_archive_segments_total", "Archive segments by what became of them.",
				prometheus.Labels{"exchange": l.Market.Exchange, "instrument": l.Market.Instrument, "result": result},
				func() float64 { return float64(value()) }))
		}
	}
	if agg != nil {
		cs = append(cs,
			metrics.Counter("arb_metric_samples_dropped_total", "Per-second market samples lost because the buffer was full.", nil,
				func() float64 { return float64(agg.Dropped()) }),
			metrics.Counter("arb_metric_pushes_failed_total", "Failed pushes of per-second market series; their samples are lost.", nil,
				func() float64 { return float64(agg.Failed()) }),
		)
	}
	return cs
}
