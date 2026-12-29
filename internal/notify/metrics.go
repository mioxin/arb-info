package notify

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/metrics"
	"github.com/mioxin/arb-info/internal/notify/notifydb"
)

// endStates are the ends of a delivery that an operator counts. A
// superseded or suppressed delivery ended as designed and is left out.
// "blocked" is a failed delivery to a private chat that is closed to the bot:
// usually the user blocked it, which is no fault.
var endStates = []string{"sent", "failed", "blocked", "unknown", "expired", "revoked"}

// deliveryMetrics counts how deliveries end, in the sender and in the
// outbox sweep of every term of this process.
type deliveryMetrics struct {
	ended *prometheus.CounterVec
	delay prometheus.Histogram
}

func newDeliveryMetrics() *deliveryMetrics {
	m := &deliveryMetrics{
		ended: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arb_notifier_deliveries_total",
			Help: "Deliveries by the state they ended in.",
		}, []string{"state"}),
		delay: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "arb_notifier_delivery_delay_seconds",
			Help:    "Age of a message's content when Telegram accepted it, not the time the delivery waited: see arb_notifier_oldest_due_age_seconds.",
			Buckets: []float64{.25, .5, 1, 2, 3, 5, 10, 20, 30, 60},
		}),
	}
	for _, state := range endStates {
		m.ended.WithLabelValues(state)
	}
	return m
}

// count adds n deliveries that got state; states that are no end, or no
// concern of the operator, do nothing.
func (m *deliveryMetrics) count(state string, n int64) {
	if slices.Contains(endStates, state) {
		m.ended.WithLabelValues(state).Add(float64(n))
	}
}

// Metrics are the notifier's collectors.
func (n *Notifier) Metrics() []prometheus.Collector {
	return slices.Concat(metrics.NATS("notifier", n.nc), metrics.Pool("notifier", n.pool),
		[]prometheus.Collector{
			metrics.Gauge("arb_notifier_leader", "1 while this process leads.", nil,
				func() float64 { return metrics.Bool(n.elector.Leading()) }),
			n.deliveries.ended, n.deliveries.delay, leaderCollector{n, n.pool},
		})
}

// leaderQueryTimeout bounds what one scrape asks PostgreSQL, and also what
// it asks NATS.
const leaderQueryTimeout = time.Second

var (
	oldestDueDesc = prometheus.NewDesc("arb_notifier_oldest_due_age_seconds",
		"Age of the oldest delivery that waits to be sent, 0 for none. Only from the leader.", nil, nil)
	haltedDesc = prometheus.NewDesc("arb_notifier_sender_halted",
		"1 while the sender is stopped because Telegram rejected the bot token. Only from the leader.", nil, nil)
	rightsDesc = prometheus.NewDesc("arb_notifier_channel_rights_ok",
		"1 while the bot has its rights in the channel. Only from the leader with a bot token and a channel.", nil, nil)
	lastPollDesc = prometheus.NewDesc("arb_notifier_last_telegram_poll_timestamp_seconds",
		"Last successful answer to the poll for bot updates, 0 before the first. Only from the leader with a bot token.", nil, nil)
	pendingDesc = prometheus.NewDesc(metrics.ConsumerPendingOpts.Name, metrics.ConsumerPendingOpts.Help,
		nil, prometheus.Labels{"consumer": ConsumerName})
)

// leaderCollector reports the queue, which is one for all replicas, from
// the leader alone. A value that cannot be read is left out: an old or a
// zero value would look healthy.
type leaderCollector struct {
	n  *Notifier
	db notifydb.DBTX
}

func (leaderCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{oldestDueDesc, haltedDesc, rightsDesc, lastPollDesc, pendingDesc} {
		ch <- d
	}
}

func (c leaderCollector) Collect(ch chan<- prometheus.Metric) {
	if !c.n.elector.Leading() {
		return
	}
	gauge := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
	}
	// Side by side and each with its own limit: an outage of one store must
	// not hide the values of the other.
	var stores sync.WaitGroup
	defer stores.Wait()
	if d := c.n.durable.Load(); d != nil {
		stores.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), leaderQueryTimeout)
			defer cancel()
			if info, err := (*d).Info(ctx); err == nil {
				gauge(pendingDesc, float64(info.NumPending))
			}
		})
	}
	stores.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), leaderQueryTimeout)
		defer cancel()
		q := notifydb.New(c.db)
		if age, err := q.OldestDue(ctx); err == nil {
			gauge(oldestDueDesc, metrics.Seconds(age))
		}
		if tg, err := q.TelegramStatus(ctx); err == nil {
			gauge(haltedDesc, metrics.Bool(tg.SenderState == senderHalted))
			// Without a bot token nobody checks the rights.
			if tg.HasChannel && tg.SenderState != senderDisabled {
				gauge(rightsDesc, metrics.Bool(tg.RightsOk))
			}
		}
	})
	if p := c.n.poller.Load(); p != nil {
		var ms int64
		if last := p.LastPoll(); !last.IsZero() {
			ms = last.UnixMilli()
		}
		gauge(lastPollDesc, metrics.Seconds(ms))
	}
}
