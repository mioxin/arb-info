package projection

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/history"
	"github.com/mioxin/arb-info/internal/signals"
)

func TestEpochMarkerCloses(t *testing.T) {
	mk := EpochMarker{Partition: "p", Epoch: 200}
	tests := []struct {
		name    string
		episode string
		want    bool
	}{
		{name: "older epoch of the partition", episode: "100.p.v1.100-a", want: true},
		{name: "same epoch", episode: "200.p.v1.100-a", want: false},
		{name: "newer epoch", episode: "300.p.v1.100-a", want: false},
		{name: "legacy hex epoch counts as 0", episode: "0123456789abcdef.p.v1.100-a", want: true},
		{name: "all-digit legacy epoch with a leading zero", episode: "0123456789012345.p.v1.100-a", want: true},
		{name: "other partition", episode: "100.q.v1.100-a", want: false},
		{name: "partition token is a prefix only", episode: "100.pp.v1.100-a", want: false},
		{name: "no partition field", episode: "100", want: false},
		{name: "size with a dot", episode: "100.p.v1.100.5-a", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mk.closes(tt.episode); got != tt.want {
				t.Fatalf("closes(%q) = %v, want %v", tt.episode, got, tt.want)
			}
		})
	}
}

// fenceStep is one message of the shared fence scenario, with the outcome
// the projection stores must report.
type fenceStep struct {
	name   string
	ev     signals.Event
	d      signals.Delivery
	want   Outcome
	closed int
}

func fenceUpsert(t *testing.T, seq uint64, partition, epoch, id string, rev, expires int64) fenceStep {
	t.Helper()
	data, _, _, _, err := signals.Encode(engine.Upsert{Type: signals.TypeUpsert, Epoch: epoch, Signal: engine.Signal{
		EpisodeID: id, Revision: rev, PresetVersion: "v1", RequestedQuote: "100", Fill: "full",
		NetProfitQuote: "1", FirstSeenMS: 900, LastSeenMS: 900, CalculatedAtMS: 900, ExpiresAtMS: expires,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return fenceStep{ev: decode(t, data), d: signals.Delivery{Subject: signals.Subject(signals.TypeUpsert, partition), StreamSeq: seq}}
}

func fenceMarker(t *testing.T, seq uint64, partition string, epoch, atMS int64) fenceStep {
	t.Helper()
	subject, _, data, err := signals.NewMarker(partition, epoch, atMS).Encode()
	if err != nil {
		t.Fatal(err)
	}
	return fenceStep{ev: decode(t, data), d: signals.Delivery{Subject: subject, StreamSeq: seq}}
}

func decode(t *testing.T, data []byte) signals.Event {
	t.Helper()
	ev, err := signals.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func (s fenceStep) expect(name string, want Outcome, closed int) fenceStep {
	s.name, s.want, s.closed = name, want, closed
	return s
}

// The episodes of the scenario: A, B and C open under epoch 100 of p, D
// under epoch 100 of q, E under epoch 200 of p.
const (
	epA = "100.p.v1.100-a"
	epB = "100.p.v1.100-b"
	epC = "100.p.v1.100-c"
	epD = "100.q.v1.100-d"
	epE = "200.p.v1.100-e"
)

// fenceScenario is the one table every lifecycle consumer runs: history
// (PostgreSQL), the Redis projection and the in-memory projection.
func fenceScenario(t *testing.T) []fenceStep {
	return []fenceStep{
		fenceUpsert(t, 1, "p", "100", epA, 1, 5000).expect("mutation without a stored epoch is dropped", EpochFenced, 0),
		fenceMarker(t, 2, "p", 100, 1000).expect("marker creates the epoch", Raised, 0),
		fenceUpsert(t, 3, "p", "100", epA, 1, 5000).expect("same-epoch mutation is applied", Applied, 0),
		fenceUpsert(t, 4, "p", "100", epB, 1, 1500).expect("an episode that expires before the raise", Applied, 0),
		fenceUpsert(t, 5, "p", "100", epC, 1, 6000).expect("a third episode", Applied, 0),
		fenceUpsert(t, 6, "p", "100", epC, 2, 6000).expect("its next revision", Applied, 0),
		fenceUpsert(t, 7, "p", "50", "50.p.v1.100-x", 1, 6000).expect("lower-epoch mutation is dropped", EpochFenced, 0),
		fenceUpsert(t, 8, "p", "300", "300.p.v1.100-y", 1, 6000).expect("higher-epoch mutation is dropped", EpochFenced, 0),
		fenceMarker(t, 9, "q", 100, 1000).expect("another partition's marker", Raised, 0),
		fenceUpsert(t, 10, "q", "100", epD, 1, 6000).expect("another partition's episode", Applied, 0),
		fenceMarker(t, 11, "p", 200, 2000).expect("raise closes exactly A and C: B expired, D is q's", Raised, 2),
		fenceUpsert(t, 12, "p", "100", epA, 2, 6000).expect("late old-epoch message is dropped", EpochFenced, 0),
		fenceMarker(t, 13, "p", 100, 2500).expect("lower marker is dropped", EpochFenced, 0),
		fenceUpsert(t, 14, "p", "200", epE, 1, 7000).expect("new-epoch upsert", Applied, 0),
		fenceUpsert(t, 15, "p", "200", epE, 2, 7000).expect("its next revision", Applied, 0),
	}
}

// closeRecord is one withdrawal a raise wrote.
type closeRecord struct {
	episode  string
	revision int64
	change   any // the decoded JSON
}

func TestEpochFenceSharedBehaviour(t *testing.T) {
	steps := fenceScenario(t)
	// History: every message through the history consumer.
	hist := historyFence(t, steps)

	stores := map[string]func(t *testing.T) store{
		"memory": func(*testing.T) store { return NewMemory("mem-1", 1000) },
		"redis": func(t *testing.T) store {
			s, _ := redisStore(t)
			if _, _, err := s.EnsureEpoch(context.Background()); err != nil {
				t.Fatal(err)
			}
			return s
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			ctx := context.Background()
			fenced := 0
			for _, step := range steps {
				commit, err := prepare(s, step.ev, step.d)
				if err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				res, err := commit(ctx)
				if err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				if res.Outcome != step.want || res.Closed != step.closed || res.StreamGap {
					t.Fatalf("%s: %+v, want %v closing %d", step.name, res, step.want, step.closed)
				}
				if res.Outcome == EpochFenced {
					fenced++
				}
			}
			st, err := s.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// The expired B stays open in both; the open, unexpired
			// episodes of history are exactly the active set.
			if got := slices.Sorted(maps.Keys(st.Active)); !slices.Equal(got, hist.open) {
				t.Fatalf("active %v, history open %v", got, hist.open)
			}
			if fenced != hist.fenced {
				t.Fatalf("epoch-fenced %d, history fenced_count %d", fenced, hist.fenced)
			}
			entries, err := s.Tail(ctx, 0, 10*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			var closes []closeRecord
			cursors := map[string]int64{}
			for _, e := range entries {
				if e.Cursor != cursors[e.View]+1 {
					t.Fatalf("view %s cursor %d after %d", e.View, e.Cursor, cursors[e.View])
				}
				cursors[e.View] = e.Cursor
				if e.Item == nil {
					closes = append(closes, closeOf(t, e.Episode, e.Change))
				}
			}
			if !maps.Equal(cursors, st.Cursors) {
				t.Fatalf("log cursors %v, snapshot cursors %v", cursors, st.Cursors)
			}
			// Mandatory parity: the history event rows of the raise equal the
			// projection's withdraw log entries.
			if !reflect.DeepEqual(closes, hist.closes) {
				t.Fatalf("withdraw log %+v, history events %+v", closes, hist.closes)
			}
		})
	}
}

// historyResult is what the history consumer kept of the scenario.
type historyResult struct {
	open   []string      // episodes not withdrawn, in order
	closes []closeRecord // the raise's event rows, in episode order
	fenced int           // fenced_count of partition p
}

func historyFence(t *testing.T, steps []fenceStep) historyResult {
	t.Helper()
	pool := historyPool(t)
	w, err := history.NewWriter(pool, "fence-test", history.DefaultMateriality(), nil)
	if err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	w.RequestRefresh = func() { refreshes++ }
	ctx := context.Background()
	for _, step := range steps {
		if err := w.Handle(ctx, step.ev, step.d); err != nil {
			t.Fatalf("history %s: %v", step.name, err)
		}
	}
	if refreshes != 2 { // the drops above no stored epoch (seq 1) and above 100 (seq 8)
		t.Fatalf("history refresh requests %d, want 2", refreshes)
	}
	var res historyResult
	rows, err := pool.Query(ctx, `SELECT episode_id FROM arb.signal_episodes WHERE withdrawn_at_ms IS NULL ORDER BY episode_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		res.open = append(res.open, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{epB, epD, epE}; !slices.Equal(res.open, want) {
		t.Fatalf("history open episodes %v, want %v", res.open, want)
	}
	rows, err = pool.Query(ctx, `SELECT episode_id, revision, payload::text FROM arb.signal_events WHERE stream_seq = 11 ORDER BY episode_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, payload string
		var rev int64
		if err := rows.Scan(&id, &rev, &payload); err != nil {
			t.Fatal(err)
		}
		c := closeOf(t, id, json.RawMessage(payload))
		if c.revision != rev {
			t.Fatalf("history event %s revision %d, payload revision %d", id, rev, c.revision)
		}
		res.closes = append(res.closes, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(res.closes) != 2 || res.closes[0].episode != epA || res.closes[0].revision != 2 || res.closes[1].episode != epC || res.closes[1].revision != 3 {
		t.Fatalf("history raise events %+v, want A rev 2 and C rev 3", res.closes)
	}
	var withdrawnAt int64
	var reason string
	if err := pool.QueryRow(ctx, `SELECT withdrawn_at_ms, withdraw_reason FROM arb.signal_episodes WHERE episode_id = $1`, epA).Scan(&withdrawnAt, &reason); err != nil {
		t.Fatal(err)
	}
	if withdrawnAt != 2000 || reason != engine.ReasonMarketUnavailable {
		t.Fatalf("closed A withdrawn at %d for %s, want 2000 market_unavailable", withdrawnAt, reason)
	}
	if err := pool.QueryRow(ctx, `SELECT fenced_count FROM arb.signal_partition_epochs WHERE partition = 'p'`).Scan(&res.fenced); err != nil {
		t.Fatal(err)
	}
	return res
}

func closeOf(t *testing.T, episode string, change json.RawMessage) closeRecord {
	t.Helper()
	var w engine.Withdrawal
	if err := json.Unmarshal(change, &w); err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(change, &decoded); err != nil {
		t.Fatal(err)
	}
	if w.EpisodeID != episode {
		t.Fatalf("withdrawal of %s logged for %s", w.EpisodeID, episode)
	}
	return closeRecord{episode: episode, revision: w.Revision, change: decoded}
}

// signalTablesLock is the advisory lock every test holds while it uses the
// signal tables; internal/history uses the same key, and go test runs the
// two packages in parallel.
const signalTablesLock = 7240501

// historyPool connects to ARB_TEST_ENGINE_DSN, a disposable, migrated
// database, holds the signal tables' test lock and clears them.
func historyPool(t *testing.T) *pgxpool.Pool {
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
	return pool
}

// TestRedisRaiseRetriesWhenAPruneRemovesACandidate exercises the two-phase
// close: a candidate pruned between the Go read and the script makes the
// script write nothing, and a re-read raise closes what is left.
func TestRedisRaiseRetriesWhenAPruneRemovesACandidate(t *testing.T) {
	s, rdb := redisStore(t)
	ctx := context.Background()
	if _, _, err := s.EnsureEpoch(ctx); err != nil {
		t.Fatal(err)
	}
	commit := func(step fenceStep) Result {
		t.Helper()
		run, err := prepare(s, step.ev, step.d)
		if err != nil {
			t.Fatal(err)
		}
		res, err := run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	commit(fenceMarker(t, 1, "p", 100, 1000))
	commit(fenceUpsert(t, 2, "p", "100", epA, 1, 2500))
	commit(fenceUpsert(t, 3, "p", "100", epC, 1, 6000))

	mk := EpochMarker{StreamSeq: 4, Partition: "p", Epoch: 200, AtMS: 2000}
	cands, err := s.raiseCandidates(ctx, mk)
	if err != nil || len(cands) != 2 {
		t.Fatalf("candidates %+v %v, want A and C", cands, err)
	}
	if n, err := s.Prune(ctx, 3000, 10); err != nil || n != 1 { // A expired at 2500
		t.Fatalf("pruned %d %v", n, err)
	}
	if _, err := s.applyRaise(ctx, mk, cands); err != errRaiseRetry {
		t.Fatalf("stale candidates: %v, want a retry", err)
	}
	if got, err := rdb.HGet(ctx, keyPepoch, "p").Result(); err != nil || got != "100" {
		t.Fatalf("retry wrote the epoch: %q %v", got, err)
	}
	if got, err := rdb.Get(ctx, keySeq).Result(); err != nil || got != "3" {
		t.Fatalf("retry moved the stream position: %q %v", got, err)
	}
	res, err := s.Raise(ctx, mk)
	if err != nil || res.Outcome != Raised || res.Closed != 1 || res.Retries != 0 {
		t.Fatalf("raise after the prune: %+v %v, want C closed", res, err)
	}
	st, err := s.Snapshot(ctx)
	if err != nil || len(st.Active) != 0 {
		t.Fatalf("active after the raise %v %v", st.Active, err)
	}
}
