package notify

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
)

// sweep runs one sweep as the outbox loop does and returns what it counted.
func sweep(t *testing.T, f *fixture) *deliveryMetrics {
	t.Helper()
	m := newDeliveryMetrics()
	o := &outbox{q: notifydb.New(f.db), clock: systemClock{}, metrics: m, logger: slog.New(slog.NewTextHandler(testWriter{t}, nil))}
	if err := o.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m
}

// checkEnded compares the counted ends; a state not in want must be 0.
func checkEnded(t *testing.T, m *deliveryMetrics, want map[string]float64) {
	t.Helper()
	for _, state := range endStates {
		if got := testutil.ToFloat64(m.ended.WithLabelValues(state)); got != want[state] {
			t.Errorf("counted %v deliveries as %s, want %v", got, state, want[state])
		}
	}
	if got := testutil.CollectAndCount(m.ended); got != len(endStates) {
		t.Errorf("%d counted states, want %d", got, len(endStates))
	}
}

// insertDelivery inserts one due delivery of the rule's current version.
func insertDelivery(t *testing.T, f *fixture, rule, owner pgtype.UUID, episode, route string, expiresAt int64) int64 {
	t.Helper()
	var id int64
	if err := f.db.QueryRow(context.Background(), `INSERT INTO arb.notify_deliveries
		(rule_id, rule_version, route_key, episode_id, arming_revision, payload_revision, target, user_id,
		 payload, calculated_at_ms, expires_at_ms, min_remaining_ms)
		SELECT rule_id, rule_version, $2, $3, 1, 1, target, $4, '{}', 0, $5, 500
		FROM arb.notify_rules WHERE rule_id = $1 RETURNING delivery_id`,
		rule, route, episode, owner, expiresAt).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) state(t *testing.T, id int64) string {
	t.Helper()
	var s string
	if err := f.db.QueryRow(context.Background(), `SELECT state FROM arb.notify_deliveries WHERE delivery_id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestOutboxSweep checks every verdict of the sweep, and that a delivery
// that can still be sent stays due.
func TestOutboxSweep(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	valid := time.Now().UnixMilli() + 60_000

	owner := f.user(t)
	sendable := insertDelivery(t, f, f.rule(t, owner, "1", "1"), owner, "e1", "r1", valid)

	edited := f.rule(t, owner, "1", "1")
	superseded := insertDelivery(t, f, edited, owner, "e2", "r2", valid)
	if _, err := f.app.Exec(ctx, `UPDATE arb.notify_rules SET rule_version = rule_version + 1 WHERE rule_id = $1`, edited); err != nil {
		t.Fatal(err)
	}

	unbound := f.user(t)
	revoked := insertDelivery(t, f, f.rule(t, unbound, "1", "1"), unbound, "e3", "r3", valid)
	if _, err := f.app.Exec(ctx, `UPDATE arb.telegram_bindings SET state = 'revoked' WHERE user_id = $1`, unbound); err != nil {
		t.Fatal(err)
	}

	attempted := f.rule(t, owner, "1", "1")
	sent := insertDelivery(t, f, attempted, owner, "e4", "r4", valid)
	if _, err := f.db.Exec(ctx, `UPDATE arb.notify_deliveries SET state = 'sent', attempts = 1, attempt_started_at = now(),
		sent_at = now(), telegram_message_id = 7 WHERE delivery_id = $1`, sent); err != nil {
		t.Fatal(err)
	}
	suppressed := insertDelivery(t, f, attempted, owner, "e5", "r4", valid)
	otherRoute := insertDelivery(t, f, attempted, owner, "e6", "r5", valid)

	expired := insertDelivery(t, f, f.rule(t, owner, "1", "1"), owner, "e7", "r6", time.Now().UnixMilli()+400)

	var channelRule pgtype.UUID
	if err := f.app.QueryRow(ctx, `INSERT INTO arb.notify_rules (target, preset_version, requested_quote, metric, threshold)
		VALUES ('channel', 'fees-v1', '1000', 'return_pct', 1) RETURNING rule_id`).Scan(&channelRule); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Exec(ctx, `UPDATE arb.telegram_settings SET channel_chat_id = -100123`); err != nil {
		t.Fatal(err)
	}
	noRights := insertDelivery(t, f, channelRule, pgtype.UUID{}, "e8", "r7", valid)

	// The sweep locks only the rows it classifies, never a sendable one,
	// so a sender's claim never waits behind it.
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := notifydb.New(tx).SweepDue(ctx, notifydb.SweepDueParams{
		Now: timestamptz(time.Now()), NowMs: time.Now().UnixMilli(), MaxAttempts: maxAttempts, Batch: sweepBatch,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(ctx, `SELECT FROM arb.notify_deliveries WHERE delivery_id = ANY($1) FOR UPDATE NOWAIT`,
		[]int64{sendable, otherRoute}); err != nil {
		t.Fatalf("the sweep locked a sendable delivery: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	checkEnded(t, sweep(t, f), map[string]float64{"revoked": 2, "expired": 1})
	for id, want := range map[int64]string{
		sendable: "pending", superseded: "superseded", revoked: "revoked", sent: "sent",
		suppressed: "suppressed", otherRoute: "pending", expired: "expired", noRights: "revoked",
	} {
		if got := f.state(t, id); got != want {
			t.Errorf("delivery %d: state %s, want %s", id, got, want)
		}
	}
}

// TestOutboxPrune checks the retention: old deliveries and closed rule
// state go, recent ones and open state stay.
func TestOutboxPrune(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	owner := f.user(t)
	rule := f.rule(t, owner, "1", "1")
	old := insertDelivery(t, f, rule, owner, "old", "r", 1)
	recent := insertDelivery(t, f, rule, owner, "recent", "r", 1)
	if _, err := f.db.Exec(ctx, `UPDATE arb.notify_deliveries SET created_at = now() - interval '31 days' WHERE delivery_id = $1`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(ctx, `INSERT INTO arb.notify_rule_state
		(rule_id, episode_id, rule_version, route_key, partition, owner_epoch, last_revision, above, closed, updated_at) VALUES
		($1, 'closed-old', 1, 'r', 'BTC', 1, 1, false, true, now() - interval '25 hours'),
		($1, 'closed-new', 1, 'r', 'BTC', 1, 1, false, true, now()),
		($1, 'open-old', 1, 'r', 'BTC', 1, 1, true, false, now() - interval '25 hours')`, rule); err != nil {
		t.Fatal(err)
	}
	o := &outbox{q: notifydb.New(f.db), clock: systemClock{}, logger: slog.Default()}
	if err := o.prune(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE delivery_id = ANY($1)`, []int64{old, recent}); got != 1 {
		t.Fatalf("deliveries left %d, want 1", got)
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_rule_state WHERE episode_id IN ('closed-new', 'open-old')`); got != 2 {
		t.Fatalf("kept states %d, want 2", got)
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_rule_state`); got != 2 {
		t.Fatalf("states left %d, want 2", got)
	}
}
