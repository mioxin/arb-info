package notify

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
)

// fakeConsumer answers Info with 7 pending messages, or hangs as during an
// outage of NATS.
type fakeConsumer struct {
	jetstream.Consumer
	hangs bool
}

func (c fakeConsumer) Info(ctx context.Context) (*jetstream.ConsumerInfo, error) {
	if c.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &jetstream.ConsumerInfo{NumPending: 7}, nil
}

// fakeDB answers the collector's queries, or hangs as during an outage of
// PostgreSQL. Like pgx, it fails when the context has already ended.
type fakeDB struct {
	notifydb.DBTX
	hangs    bool
	telegram notifydb.TelegramStatusRow
}

func (d fakeDB) QueryRow(ctx context.Context, _ string, _ ...any) pgx.Row {
	if d.hangs {
		<-ctx.Done()
	}
	return fakeRow{ctx.Err(), d.telegram}
}

type fakeRow struct {
	err      error
	telegram notifydb.TelegramStatusRow
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	switch v := dest[0].(type) {
	case *int64: // the age of the oldest delivery
		*v = 42_000
	case *string: // the state of the sender and the channel
		*v, *dest[1].(*bool), *dest[3].(*bool) = r.telegram.SenderState, r.telegram.RightsOk, r.telegram.HasChannel
	}
	return nil
}

// TestLeaderMetrics takes one store away at a time: the metrics of the
// other must stay, and the scrape must not wait for both in turn.
func TestLeaderMetrics(t *testing.T) {
	const (
		pending = "arb_consumer_pending_messages"
		oldest  = "arb_notifier_oldest_due_age_seconds"
		halted  = "arb_notifier_sender_halted"
		rights  = "arb_notifier_channel_rights_ok"
	)
	status := func(state string, channel, rightsOK bool) notifydb.TelegramStatusRow {
		return notifydb.TelegramStatusRow{SenderState: state, HasChannel: channel, RightsOk: rightsOK}
	}
	stopped := status(senderHalted, false, false)
	for _, tc := range []struct {
		name             string
		standby          bool
		natsAway, pgAway bool
		telegram         notifydb.TelegramStatusRow
		want             map[string]float64
	}{
		{name: "leader", telegram: stopped, want: map[string]float64{pending: 7, oldest: 42, halted: 1}},
		{name: "NATS away", natsAway: true, telegram: stopped, want: map[string]float64{oldest: 42, halted: 1}},
		{name: "PostgreSQL away", pgAway: true, want: map[string]float64{pending: 7}},
		{name: "both away", natsAway: true, pgAway: true, want: map[string]float64{}},
		{name: "standby", standby: true, telegram: status(senderRunning, true, true), want: map[string]float64{}},
		{name: "channel", telegram: status(senderRunning, true, true),
			want: map[string]float64{pending: 7, oldest: 42, halted: 0, rights: 1}},
		{name: "channel without rights", telegram: status(senderRunning, true, false),
			want: map[string]float64{pending: 7, oldest: 42, halted: 0, rights: 0}},
		{name: "channel without a bot token", telegram: status(senderDisabled, true, false),
			want: map[string]float64{pending: 7, oldest: 42, halted: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &Notifier{elector: &Elector{}}
			n.elector.leading.Store(!tc.standby)
			var consumer jetstream.Consumer = fakeConsumer{hangs: tc.natsAway}
			n.durable.Store(&consumer)
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(leaderCollector{n, fakeDB{hangs: tc.pgAway, telegram: tc.telegram}})

			start := time.Now()
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took > leaderQueryTimeout*3/2 {
				t.Errorf("the scrape took %v, want about %v at most", took, leaderQueryTimeout)
			}
			got := map[string]float64{}
			for _, f := range families {
				got[f.GetName()] = f.GetMetric()[0].GetGauge().GetValue()
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
