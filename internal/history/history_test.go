package history

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/cockroachdb/apd/v3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/signals"
)

func TestNetMoved(t *testing.T) {
	limit := apd.New(1, -1)
	cases := []struct {
		old, new string
		want     bool
	}{
		{"1.00", "1.05", false},
		{"1.00", "1.10", true},
		{"1.00", "0.90", true},
		{"1.00", "-0.01", true},
		{"0", "0", false},
		{"0", "0.01", true},
		{"-2", "-2.1", false},
	}
	for _, c := range cases {
		if got := netMoved(c.old, c.new, limit); got != c.want {
			t.Errorf("netMoved(%s, %s) = %v, want %v", c.old, c.new, got, c.want)
		}
	}
}

// signalTablesLock is the advisory lock every test holds while it uses the
// signal tables: the history and projection packages both clear them, and
// go test runs packages in parallel. internal/projection uses the same key.
const signalTablesLock = 7240501

// testPool connects to ARB_TEST_ENGINE_DSN: a disposable, migrated
// database whose signal tables the test clears. The fixtures' partition
// synthetic_BTC starts fenced to epoch 1, the epoch of the fixtures.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn, adminDSN := os.Getenv("ARB_TEST_ENGINE_DSN"), os.Getenv("ARB_TEST_POSTGRES_ADMIN_DSN")
	if dsn == "" || adminDSN == "" {
		t.Skip("ARB_TEST_ENGINE_DSN and ARB_TEST_POSTGRES_ADMIN_DSN not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// The engine may not delete from every table; the superuser clears them.
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `SELECT pg_advisory_lock($1)`, signalTablesLock); err != nil {
		t.Fatal(err)
	}
	clear := func() error {
		_, err := admin.Exec(ctx,
			`DELETE FROM arb.signal_events; DELETE FROM arb.signal_episodes;
			 DELETE FROM arb.signal_history_gaps; DELETE FROM arb.signal_consumer_offsets;
			 DELETE FROM arb.signal_partition_epochs`)
		return err
	}
	// Leave the shared stack as found: the lifecycle scenarios run next.
	t.Cleanup(func() {
		if err := clear(); err != nil {
			t.Error(err)
		}
		if _, err := admin.Exec(ctx, `SELECT pg_advisory_unlock($1)`, signalTablesLock); err != nil {
			t.Error(err)
		}
		_ = admin.Close(ctx)
		pool.Close()
	})
	if err := clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO arb.signal_partition_epochs (partition, epoch) VALUES ('synthetic_BTC', 1)`); err != nil {
		t.Fatal(err)
	}
	return pool
}

func upsertEvent(t *testing.T, id string, rev int64, fill, net string, at int64) signals.Event {
	t.Helper()
	return mustDecode(t, engine.Upsert{Type: signals.TypeUpsert, Epoch: "1", Signal: engine.Signal{
		EpisodeID: id, Revision: rev, PresetVersion: "p1", RequestedQuote: "100", Fill: fill,
		NetProfitQuote: net, FirstSeenMS: 1000, LastSeenMS: at, CalculatedAtMS: at, ExpiresAtMS: at + 500,
	}})
}

func withdrawEvent(t *testing.T, id string, rev int64, at int64) signals.Event {
	t.Helper()
	return mustDecode(t, engine.Withdrawal{
		Type: signals.TypeWithdraw, Epoch: "1", EpisodeID: id, Revision: rev,
		WithdrawnAtMS: at, ExpiresAtMS: at + 100, Reason: "no_opportunity",
	})
}

func mustDecode(t *testing.T, m engine.Mutation) signals.Event {
	t.Helper()
	data, _, _, _, err := signals.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := signals.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func delivery(seq uint64) signals.Delivery {
	return signals.Delivery{Subject: "signal.upsert.v1.synthetic_BTC", StreamSeq: seq}
}

func storedRevisions(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var out string
	err := pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(revision::text, ',' ORDER BY revision), '') FROM arb.signal_events WHERE episode_id = $1`, id).Scan(&out)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWriterStoresMaterialRevisionsAndSummary(t *testing.T) {
	pool := testPool(t)
	w, err := NewWriter(pool, "history", DefaultMateriality(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	steps := []signals.Event{
		upsertEvent(t, "ep", 1, "full", "1.00", 1000),    // first: stored
		upsertEvent(t, "ep", 2, "full", "1.05", 1100),    // 5 %: skipped
		upsertEvent(t, "ep", 3, "full", "1.12", 1200),    // 12 %: stored
		upsertEvent(t, "ep", 4, "partial", "1.12", 1300), // fill change: stored
		upsertEvent(t, "ep", 5, "partial", "1.13", 6400), // 5.1 s later: stored
		upsertEvent(t, "ep", 6, "partial", "1.13", 6500), // skipped
		withdrawEvent(t, "ep", 7, 6600),                  // withdrawal: stored
	}
	for i, ev := range steps {
		if err := w.Handle(ctx, ev, delivery(uint64(i+1))); err != nil {
			t.Fatalf("event %d: %v", i+1, err)
		}
	}
	if got := storedRevisions(t, pool, "ep"); got != "1,3,4,5,7" {
		t.Fatalf("stored revisions %s, want 1,3,4,5,7", got)
	}
	var last int64
	var reason string
	if err := pool.QueryRow(ctx, `SELECT last_revision, withdraw_reason FROM arb.signal_episodes WHERE episode_id='ep'`).Scan(&last, &reason); err != nil {
		t.Fatal(err)
	}
	if last != 7 || reason != "no_opportunity" {
		t.Fatalf("summary last_revision=%d reason=%s", last, reason)
	}

	// An older revision delivered late changes nothing.
	if err := w.Handle(ctx, upsertEvent(t, "ep", 6, "full", "9", 9000), delivery(8)); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT last_revision FROM arb.signal_episodes WHERE episode_id='ep'`).Scan(&last); err != nil || last != 7 {
		t.Fatalf("late revision moved the summary to %d (%v)", last, err)
	}
}

func TestWriterIsIdempotentAndRecordsStreamGaps(t *testing.T) {
	pool := testPool(t)
	w, err := NewWriter(pool, "history", DefaultMateriality(), nil)
	if err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	w.RequestRefresh = func() { refreshes++ }
	ctx := context.Background()
	first := upsertEvent(t, "a", 1, "full", "1", 1000)
	for range 3 { // a redelivery after a crash before ack
		if err := w.Handle(ctx, first, delivery(5)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Handle(ctx, upsertEvent(t, "b", 1, "full", "1", 1000), delivery(9)); err != nil {
		t.Fatal(err)
	}
	var events, gaps, from, to, lost int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM arb.signal_events`).Scan(&events); err != nil || events != 2 {
		t.Fatalf("events %d (%v), want 2", events, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*), min(from_seq), max(to_seq), sum(lost_count) FROM arb.signal_history_gaps WHERE kind='stream'`).Scan(&gaps, &from, &to, &lost); err != nil {
		t.Fatal(err)
	}
	if gaps != 1 || from != 6 || to != 8 || lost != 3 {
		t.Fatalf("stream gaps=%d range %d-%d lost %d, want one gap 6-8 lost 3", gaps, from, to, lost)
	}
	if refreshes != 1 {
		t.Fatalf("refresh requests after the gap %d, want 1", refreshes)
	}

	// A recreated stream starts again at 1: the event is stored, not
	// skipped as a duplicate, and the position follows the new stream.
	if err := w.Handle(ctx, upsertEvent(t, "c", 1, "full", "1", 1000), delivery(1)); err != nil {
		t.Fatal(err)
	}
	if got := storedRevisions(t, pool, "c"); got != "1" {
		t.Fatalf("event after stream reset stored %q, want revision 1", got)
	}
	if err := w.Handle(ctx, upsertEvent(t, "d", 1, "full", "1", 1000), delivery(2)); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM arb.signal_history_gaps WHERE kind='stream'`).Scan(&gaps); err != nil || gaps != 1 {
		t.Fatalf("stream gaps after reset %d (%v), want still 1", gaps, err)
	}
}

func TestPublishLossAndPrune(t *testing.T) {
	pool := testPool(t)
	w, err := NewWriter(pool, "history", DefaultMateriality(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := w.RecordPublishLoss(ctx, 1000, 2000, 7); err != nil {
		t.Fatal(err)
	}
	if err := w.Handle(ctx, upsertEvent(t, "old", 1, "full", "1", 1000), delivery(1)); err != nil {
		t.Fatal(err)
	}
	n, err := w.Prune(ctx, time.Now().Add(-time.Hour), 100)
	if err != nil || n != 0 {
		t.Fatalf("prune of recent rows deleted %d (%v)", n, err)
	}
	for i := range 4 {
		if err := w.RecordPublishLoss(ctx, int64(i), int64(i)+1, 1); err != nil {
			t.Fatal(err)
		}
	}
	// A batch of 2 must still remove all five gaps, the event and the episode.
	n, err = w.Prune(ctx, time.Now().Add(time.Hour), 2)
	if err != nil || n != 7 {
		t.Fatalf("prune deleted %d (%v), want 7 rows across batches", n, err)
	}
}

func TestBadSubjectIsPermanent(t *testing.T) {
	pool := testPool(t)
	w, _ := NewWriter(pool, "history", DefaultMateriality(), nil)
	err := w.Handle(context.Background(), upsertEvent(t, "x", 1, "full", "1", 1), signals.Delivery{Subject: "other", StreamSeq: 1})
	if !errors.Is(err, signals.ErrPermanent) {
		t.Fatalf("err %v, want permanent", err)
	}
}

func markerEvent(t *testing.T, partition string, epoch, atMS int64) signals.Event {
	t.Helper()
	_, _, data, err := signals.NewMarker(partition, epoch, atMS).Encode()
	if err != nil {
		t.Fatal(err)
	}
	ev, err := signals.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestWriterFenceCountsDropsAndRefreshesOnHigherEpoch(t *testing.T) {
	pool := testPool(t)
	w, err := NewWriter(pool, "history", DefaultMateriality(), nil)
	if err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	w.RequestRefresh = func() { refreshes++ }
	ctx := context.Background()
	at := func(subjectType string, seq uint64) signals.Delivery {
		return signals.Delivery{Subject: signals.Subject(subjectType, "q"), StreamSeq: seq}
	}
	upsert := func(epoch, id string) signals.Event {
		return mustDecode(t, engine.Upsert{Type: signals.TypeUpsert, Epoch: epoch, Signal: engine.Signal{
			EpisodeID: id, Revision: 1, PresetVersion: "p1", RequestedQuote: "100", Fill: "full",
			NetProfitQuote: "1", FirstSeenMS: 1000, LastSeenMS: 1000, CalculatedAtMS: 1000, ExpiresAtMS: 1500,
		}})
	}
	steps := []struct {
		name      string
		ev        signals.Event
		d         signals.Delivery
		refreshes int
	}{
		{"mutation without a stored epoch is dropped and asks for a refresh", upsert("1", "1.q.p1.100-a"), at(signals.TypeUpsert, 1), 1},
		{"legacy mutation is dropped without a refresh", upsert("0123456789abcdef", "0123456789abcdef.q.p1.100-b"), at(signals.TypeUpsert, 2), 1},
		{"marker raises over the counters-only row", markerEvent(t, "q", 5, 1000), at(signals.TypeEpoch, 3), 1},
		{"same-epoch mutation is applied", upsert("5", "5.q.p1.100-c"), at(signals.TypeUpsert, 4), 1},
		{"higher-epoch mutation is dropped and asks for a refresh", upsert("9", "9.q.p1.100-d"), at(signals.TypeUpsert, 5), 2},
	}
	for _, s := range steps {
		if err := w.Handle(ctx, s.ev, s.d); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if refreshes != s.refreshes {
			t.Fatalf("%s: %d refresh requests, want %d", s.name, refreshes, s.refreshes)
		}
	}
	var epoch, fenced, lastSeq int64
	if err := pool.QueryRow(ctx, `SELECT epoch, fenced_count, last_fenced_seq FROM arb.signal_partition_epochs WHERE partition = 'q'`).Scan(&epoch, &fenced, &lastSeq); err != nil {
		t.Fatal(err)
	}
	if epoch != 5 || fenced != 3 || lastSeq != 5 {
		t.Fatalf("partition q epoch %d fenced %d last %d, want 5, 3, 5", epoch, fenced, lastSeq)
	}
	var episodes, owner int64
	if err := pool.QueryRow(ctx, `SELECT count(*), max(owner_epoch) FROM arb.signal_episodes WHERE partition = 'q'`).Scan(&episodes, &owner); err != nil {
		t.Fatal(err)
	}
	if episodes != 1 || owner != 5 {
		t.Fatalf("partition q has %d episodes with owner epoch %d, want 1 under 5", episodes, owner)
	}

	err = w.Handle(ctx, markerEvent(t, "other", 6, 1000), at(signals.TypeEpoch, 6))
	if !errors.Is(err, signals.ErrPermanent) {
		t.Fatalf("marker on another partition's subject: %v, want permanent", err)
	}
}
