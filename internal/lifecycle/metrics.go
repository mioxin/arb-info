package lifecycle

import (
	"maps"
	"slices"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/metrics"
	"github.com/mioxin/arb-info/internal/partition"
	"github.com/mioxin/arb-info/internal/signals"
)

// Metrics are the engine side's collectors.
func (e *Engine) Metrics() []prometheus.Collector {
	cs := slices.Concat(e.host.Metrics(), e.proj.Metrics(),
		metrics.NATS("publisher", e.pubConn), metrics.NATS("consumers", e.subConn),
		metrics.Pool("engine", e.pool),
		[]prometheus.Collector{e.pending, e.pruneFailures,
			metrics.Gauge("arb_ownership_last_poll_timestamp_seconds", "Last successful look at the ownership table, 0 before the first.", nil,
				func() float64 { return metrics.Seconds(e.super.Status().LastPollMS) }),
		})
	// Every engine reports every row of the topology, so a row that nobody
	// serves is a 0 and not a missing series.
	for _, p := range append(slices.Sorted(maps.Keys(e.assets)), partition.Consumers) {
		cs = append(cs, metrics.Gauge("arb_partition_serving", "1 while this engine serves the partition, or the consumer role.",
			prometheus.Labels{"partition": p}, func() float64 { return metrics.Bool(e.serves(p)) }))
	}
	for result, value := range map[string]func(signals.PublisherStats) uint64{
		"acked":     func(s signals.PublisherStats) uint64 { return s.Acked },
		"duplicate": func(s signals.PublisherStats) uint64 { return s.Duplicate },
		"dropped":   func(s signals.PublisherStats) uint64 { return s.Dropped },
		"failed":    func(s signals.PublisherStats) uint64 { return s.Failed },
	} {
		cs = append(cs, metrics.Counter("arb_engine_mutations_total", "Signal changes by the result of their publication. Dropped and failed ones leave a gap in the history.",
			prometheus.Labels{"result": result}, func() float64 { return float64(value(e.publisher.Stats())) }))
	}
	return cs
}

func (e *Engine) serves(p string) bool {
	return slices.ContainsFunc(e.super.Status().Rows, func(r HeldStatus) bool { return r.Partition == p && r.Started })
}

// Metrics are the API's collectors.
func (a *API) Metrics() []prometheus.Collector {
	return slices.Concat(a.server.Metrics(), a.streams.Metrics(), []prometheus.Collector{a.refused},
		metrics.Pool("requests", a.pool), metrics.Pool("streams", a.sweep), metrics.Pool("history", a.logs))
}
