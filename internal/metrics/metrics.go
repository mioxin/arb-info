// Package metrics holds what the services' Prometheus metrics have in
// common. Each component returns its own collectors, normally functions that
// read a counter the component keeps anyway, and internal/service registers
// them in the process's one registry and serves them at GET /metrics.
//
// Every metric is listed in docs/reference/metrics.md and in the catalog of
// the package metricscheck, which also bounds the label values.
package metrics

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/natsconn"
)

// Gauge reads its value from f at every scrape. labels are constant; f must
// be safe for concurrent use.
func Gauge(name, help string, labels prometheus.Labels, f func() float64) prometheus.Collector {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help, ConstLabels: labels}, f)
}

// Counter is Gauge for a value that only grows while the process lives.
func Counter(name, help string, labels prometheus.Labels, f func() float64) prometheus.Collector {
	return prometheus.NewCounterFunc(prometheus.CounterOpts{Name: name, Help: help, ConstLabels: labels}, f)
}

// Seconds converts the milliseconds the services count in.
func Seconds(ms int64) float64 { return float64(ms) / 1000 }

// Delay is the time in seconds between two Unix times in milliseconds. The
// two may come from different clocks. It is 0 rather than negative, because
// a negative observation would make the sum of a histogram fall, which looks
// like a restart.
func Delay(fromMS, toMS int64) float64 { return Seconds(max(0, toMS-fromMS)) }

// Bool is 1 for true and 0 for false.
func Bool(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ConsumerPendingOpts describes the backlog of a JetStream consumer, which
// the engine reports for its two consumers and the notifier for its own.
var ConsumerPendingOpts = prometheus.GaugeOpts{
	Name: "arb_consumer_pending_messages",
	Help: "Messages of the signal stream that the consumer has not received yet. Only from the process that runs the consumer.",
}

// NATS reports one connection, named by its use in the process.
func NATS(connection string, nc *natsconn.Conn) []prometheus.Collector {
	l := prometheus.Labels{"connection": connection}
	return []prometheus.Collector{
		Gauge("arb_nats_connected", "1 while the connection to NATS is up.", l,
			func() float64 { return Bool(nc.IsConnected()) }),
		Counter("arb_nats_reconnects_total", "Times the connection to NATS was lost and made again.", l,
			func() float64 { return float64(nc.Stats().Reconnects) }),
		Counter("arb_nats_refused_total", "Messages, subscriptions and logins that NATS refused because the user has no right to them or its key is unknown.", l,
			func() float64 { return float64(nc.Refused()) }),
	}
}

// Pool reports one PostgreSQL connection pool, named by its use in the
// process.
func Pool(name string, p *pgxpool.Pool) []prometheus.Collector {
	l := prometheus.Labels{"pool": name}
	return []prometheus.Collector{
		Gauge("arb_db_pool_connections_in_use", "PostgreSQL connections in use.", l,
			func() float64 { return float64(p.Stat().AcquiredConns()) }),
		Gauge("arb_db_pool_connections_max", "Largest number of PostgreSQL connections of the pool.", l,
			func() float64 { return float64(p.Stat().MaxConns()) }),
		Counter("arb_db_pool_wait_seconds_total", "Time spent waiting for a connection because none was idle.", l,
			func() float64 { return p.Stat().EmptyAcquireWaitTime().Seconds() }),
	}
}
