package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
)

// TestConsumerStaleTerm drives the consumer with a term whose liveness is
// unproven (a frozen process that resumed): Handle waits instead of
// committing, and the offset row check refuses to go on.
func TestConsumerStaleTerm(t *testing.T) {
	f := newFixture(t)
	f.consumer(t).handle(t, markerEvent(t, 1), 1)
	h := f.consumerFrom(t, time.Now().Add(-time.Hour))
	ev := upsertEvent(t, "1", testEpisode, 1, "1", 0)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := h.Handle(ctx, ev, delivered(ev, 2)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Handle on a stale term: %v, want the attempt deadline", err)
	}
	if got := f.offset(t); got != 1 || h.stats.Committed.Load() != 0 {
		t.Fatalf("a stale term committed: offset %d, committed %d", got, h.stats.Committed.Load())
	}
	tx, err := f.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	store := &txStore{c: h.consumer, q: notifydb.New(tx)}
	if _, _, err := store.LockOffset(t.Context()); !errors.Is(err, errStale) {
		t.Fatalf("LockOffset on a stale term: %v, want errStale", err)
	}
}

// TestConsumerReplayAfterEdit replays, after a rule edit, the unexpired
// upsert of an episode that was armed and then withdrawn (a rewound
// durable): the episode stays closed and nothing alerts.
func TestConsumerReplayAfterEdit(t *testing.T) {
	f := newFixture(t)
	rule := f.rule(t, f.user(t), "5", "5")
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	armed := upsertEvent(t, "1", testEpisode, 1, "6", 0)
	h.handle(t, armed, 2)
	withdrawn := withdrawEvent(t, "1", testEpisode, 2)
	h.handle(t, withdrawn, 3)
	if _, err := f.app.Exec(t.Context(), `UPDATE arb.notify_rules SET rule_version = rule_version + 1 WHERE rule_id = $1`, rule); err != nil {
		t.Fatal(err)
	}
	if err := h.cache.load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(t.Context(), `UPDATE arb.notify_consumer_offset SET stream_seq = 1`); err != nil {
		t.Fatal(err)
	}
	h.handle(t, armed, 2)
	h.handle(t, withdrawn, 3)
	h.handle(t, upsertEvent(t, "1", testEpisode, 3, "7", 0), 4) // after the close: nothing
	if d := f.deliveries(t); len(d) != 1 || d[0].State != "superseded" {
		t.Fatalf("the replay after an edit alerted: %+v", d)
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_rule_state WHERE closed`); got != 1 {
		t.Fatal("the replay reopened the withdrawn episode")
	}
}

// TestConsumerFence covers the shared fence rows through the notifier's
// Store: a marker raises the stored epoch, a mutation of another epoch is
// dropped and counted, and the stream position advances for both.
func TestConsumerFence(t *testing.T) {
	f := newFixture(t)
	h := f.consumer(t)
	h.handle(t, upsertEvent(t, "1", testEpisode, 1, "9", 0), 1) // no stored epoch yet: dropped
	h.handle(t, markerEvent(t, 1), 2)
	h.handle(t, upsertEvent(t, "1", testEpisode, 2, "1", 0), 3)
	if got := f.count(t, `SELECT epoch FROM arb.notify_partition_epochs WHERE partition = 'BTC'`); got != 1 {
		t.Fatalf("stored epoch %d, want 1", got)
	}
	if got := f.count(t, `SELECT fenced_count FROM arb.notify_partition_epochs WHERE partition = 'BTC'`); got != 1 {
		t.Fatalf("fenced count %d, want 1", got)
	}
	if got := f.count(t, `SELECT stream_seq FROM arb.notify_consumer_offset WHERE consumer = 'notifier'`); got != 3 {
		t.Fatalf("stored offset %d, want 3", got)
	}
}

// TestConsumerAlerts walks one episode through an alert, its refresh, a
// redelivery, re-arming, a second crossing and the withdrawal.
func TestConsumerAlerts(t *testing.T) {
	f := newFixture(t)
	f.rule(t, f.user(t), "5", "4")
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	h.handle(t, upsertEvent(t, "1", testEpisode, 1, "4.5", 0), 2) // below: nothing
	h.handle(t, upsertEvent(t, "1", testEpisode, 2, "5.5", 0), 3) // crossing
	d := f.deliveries(t)
	if len(d) != 1 || d[0].State != "pending" || d[0].ArmingRevision != 2 || d[0].Net != "5.5" || d[0].MinRemainingMS != 500 {
		t.Fatalf("after the crossing: %+v", d)
	}
	if h.wakes.Load() != 1 {
		t.Fatalf("outbox woken %d times, want 1", h.wakes.Load())
	}
	later := time.Now().UnixMilli() + 120_000
	h.handle(t, upsertEvent(t, "1", testEpisode, 3, "6", later), 4) // still armed: refresh
	h.handle(t, upsertEvent(t, "1", testEpisode, 3, "6", later), 4) // redelivered: nothing
	d = f.deliveries(t)
	if len(d) != 1 || d[0].Net != "6" || d[0].PayloadRevision != 3 || d[0].ExpiresAtMS != later {
		t.Fatalf("after the refresh: %+v", d)
	}
	h.handle(t, upsertEvent(t, "1", testEpisode, 4, "3.9", 0), 5) // re-armed: superseded
	h.handle(t, upsertEvent(t, "1", testEpisode, 5, "5", 0), 6)   // second crossing
	h.handle(t, withdrawEvent(t, "1", testEpisode, 6), 7)
	d = f.deliveries(t)
	if len(d) != 2 || d[0].State != "superseded" || d[1].ArmingRevision != 5 || d[1].State != "superseded" {
		t.Fatalf("after re-arm, crossing and withdrawal: %+v", d)
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_rule_state WHERE closed AND NOT above AND last_revision = 6`); got != 1 {
		t.Fatalf("closed states %d, want 1", got)
	}
	h.handle(t, upsertEvent(t, "1", testEpisode, 7, "9", 0), 8) // after the close: nothing
	if len(f.deliveries(t)) != 2 {
		t.Fatal("a closed episode alerted again")
	}
}

// TestConsumerRefreshRequests checks that a stream gap and a dropped
// mutation of a higher epoch both request an engine refresh.
func TestConsumerRefreshRequests(t *testing.T) {
	f := newFixture(t)
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	h.handle(t, upsertEvent(t, "1", testEpisode, 1, "1", 0), 2)
	if h.refreshs.Load() != 0 {
		t.Fatal("refresh requested without a gap")
	}
	h.handle(t, upsertEvent(t, "1", testEpisode, 2, "1", 0), 5)
	if h.refreshs.Load() != 1 || f.count(t, `SELECT lost_count FROM arb.notify_stream_gaps WHERE from_seq = 3 AND to_seq = 4`) != 2 {
		t.Fatalf("gap: refreshes %d", h.refreshs.Load())
	}
	h.handle(t, upsertEvent(t, "2", "2.BTC.fees-v1.1000-b", 1, "1", 0), 6)
	if h.refreshs.Load() != 2 {
		t.Fatalf("higher epoch: refreshes %d, want 2", h.refreshs.Load())
	}
}

// TestConsumerReplay replays the stream from an earlier sequence (a
// recreated durable or stream): the revision guard stops every replayed
// event and no delivery is created twice.
func TestConsumerReplay(t *testing.T) {
	f := newFixture(t)
	f.rule(t, f.user(t), "5", "5")
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	for rev := int64(1); rev <= 4; rev++ {
		h.handle(t, upsertEvent(t, "1", testEpisode, rev, []string{"1", "6", "1", "7"}[rev-1], 0), uint64(rev+1))
	}
	if d := f.deliveries(t); len(d) != 2 {
		t.Fatalf("deliveries before the replay: %+v", d)
	}
	for rev := int64(1); rev <= 4; rev++ {
		h.handle(t, upsertEvent(t, "1", testEpisode, rev, []string{"1", "6", "1", "7"}[rev-1], 0), uint64(rev+1))
	}
	if d := f.deliveries(t); len(d) != 2 {
		t.Fatalf("deliveries after the replay: %+v", d)
	}
	if got := h.stats.ReplayGuarded.Load(); got != 4 {
		t.Fatalf("replay_guarded %d, want 4", got)
	}
}

// TestConsumerExpiredEvents checks that an expired upsert never alerts.
func TestConsumerExpiredEvents(t *testing.T) {
	f := newFixture(t)
	f.rule(t, f.user(t), "5", "5")
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	h.handle(t, upsertEvent(t, "1", testEpisode, 1, "9", time.Now().UnixMilli()-1), 2)
	if d := f.deliveries(t); len(d) != 0 || h.stats.ExpiredSkipped.Load() != 1 {
		t.Fatalf("expired event: deliveries %+v, skipped %d", d, h.stats.ExpiredSkipped.Load())
	}
	// Still valid, but for less than the 500 ms a send requires: the alert
	// belongs to the next revision, which can be sent.
	h.handle(t, upsertEvent(t, "1", testEpisode, 2, "9", time.Now().UnixMilli()+400), 3)
	if d := f.deliveries(t); len(d) != 0 || h.stats.ExpiredSkipped.Load() != 2 {
		t.Fatalf("event too late to send: deliveries %+v, skipped %d", d, h.stats.ExpiredSkipped.Load())
	}
	h.handle(t, upsertEvent(t, "1", testEpisode, 3, "9", 0), 4)
	if d := f.deliveries(t); len(d) != 1 || d[0].State != "pending" || d[0].ArmingRevision != 3 {
		t.Fatalf("deliveries %+v, want one armed by revision 3", d)
	}
}

// TestConsumerRuleDeletedInFlight deletes a rule while an event that
// matches it is in flight (the cache still has it): the delivery is
// inserted without an error, and the sweep supersedes it.
func TestConsumerRuleDeletedInFlight(t *testing.T) {
	f := newFixture(t)
	rule := f.rule(t, f.user(t), "5", "5")
	h := f.consumer(t)
	if _, err := f.app.Exec(t.Context(), `UPDATE arb.notify_rules SET deleted_at = now() WHERE rule_id = $1`, rule); err != nil {
		t.Fatal(err)
	}
	h.handle(t, markerEvent(t, 1), 1)
	h.handle(t, upsertEvent(t, "1", testEpisode, 1, "9", 0), 2)
	if d := f.deliveries(t); len(d) != 1 || d[0].State != "pending" {
		t.Fatalf("in-flight delivery: %+v", d)
	}
	sweep(t, f)
	if d := f.deliveries(t); d[0].State != "superseded" {
		t.Fatalf("after the sweep: %+v", d)
	}
}

// TestConsumerSuppression checks min_interval at crossing time: only an
// attempted delivery (sending, sent, unknown) of the rule and route
// suppresses a crossing, and the suppressed crossing is consumed.
func TestConsumerSuppression(t *testing.T) {
	f := newFixture(t)
	f.rule(t, f.user(t), "5", "4")
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	h.handle(t, upsertEvent(t, "1", "1.BTC.fees-v1.1000-a", 1, "6", 0), 2)
	// Episode a's alert is superseded before it was attempted: it does
	// not consume episode b's crossing.
	h.handle(t, withdrawEvent(t, "1", "1.BTC.fees-v1.1000-a", 2), 3)
	h.handle(t, upsertEvent(t, "1", "1.BTC.fees-v1.1000-b", 1, "6", 0), 4)
	d := f.deliveries(t)
	if len(d) != 2 || d[0].State != "superseded" || d[1].State != "pending" {
		t.Fatalf("after episode b: %+v", d)
	}
	// Episode b's alert is attempted: episode c's crossing on the same
	// route is suppressed and consumed.
	if _, err := f.db.Exec(t.Context(), `UPDATE arb.notify_deliveries SET state = 'sent', attempts = 1,
		attempt_started_at = now(), sent_at = now(), telegram_message_id = 1 WHERE delivery_id = $1`, d[1].ID); err != nil {
		t.Fatal(err)
	}
	h.handle(t, upsertEvent(t, "1", "1.BTC.fees-v1.1000-c", 1, "6", 0), 5)
	h.handle(t, upsertEvent(t, "1", "1.BTC.fees-v1.1000-c", 2, "7", 0), 6)
	if d := f.deliveries(t); len(d) != 2 || h.stats.SuppressedCrossings.Load() != 1 {
		t.Fatalf("suppressed crossing: deliveries %+v, suppressed %d", d, h.stats.SuppressedCrossings.Load())
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_rule_state WHERE episode_id = '1.BTC.fees-v1.1000-c' AND above`); got != 1 {
		t.Fatal("the suppressed crossing was not consumed")
	}
}

// TestConsumerEpochClose checks that a marker raise closes the older
// epoch's episodes and supersedes their unsent alerts.
func TestConsumerEpochClose(t *testing.T) {
	f := newFixture(t)
	f.rule(t, f.user(t), "5", "5")
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	h.handle(t, upsertEvent(t, "1", testEpisode, 1, "6", 0), 2)
	h.handle(t, markerEvent(t, 2), 3)
	if d := f.deliveries(t); len(d) != 1 || d[0].State != "superseded" {
		t.Fatalf("after the raise: %+v", d)
	}
	if got := f.count(t, `SELECT count(*) FROM arb.notify_rule_state WHERE closed`); got != 1 {
		t.Fatalf("closed states %d, want 1", got)
	}
}

// TestConsumerStalledTransaction stalls a transaction that holds the
// offset row (a frozen leader's pool session): the role's
// idle_in_transaction_session_timeout ends it, and the consumer commits the
// next message within about 6 s.
func TestConsumerStalledTransaction(t *testing.T) {
	f := newFixture(t)
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	ctx := t.Context()
	stalled, err := pgx.Connect(ctx, f.cfg.PostgresDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close(context.Background())
	tx, err := stalled.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT stream_seq FROM arb.notify_consumer_offset WHERE consumer = 'notifier' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	ev := upsertEvent(t, "1", testEpisode, 1, "1", 0)
	for {
		actx, cancel := context.WithTimeout(ctx, f.cfg.AckWait/3)
		err := h.Handle(actx, ev, delivered(ev, 2))
		cancel()
		if err == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("consumer still blocked: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if took := time.Since(start); took > 7*time.Second {
		t.Fatalf("the next message committed after %s, want about 6 s", took)
	}
	if got := f.count(t, `SELECT stream_seq FROM arb.notify_consumer_offset WHERE consumer = 'notifier'`); got != 2 {
		t.Fatalf("offset %d, want 2", got)
	}
	_, err = tx.Exec(ctx, `SELECT 1`)
	var pgErr *pgconn.PgError
	if err == nil || !(errors.As(err, &pgErr) && pgErr.Code == "25P03" || strings.Contains(err.Error(), "closed") || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "terminat")) {
		t.Fatalf("the stalled session survived: %v", err)
	}
}
