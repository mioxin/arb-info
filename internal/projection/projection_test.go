package projection

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// store is the write side shared by Memory and Redis.
type store interface {
	Source
	committer
}

// in places a mutation under a partition's ownership epoch.
func (m Mutation) in(partition string, epoch int64) Mutation {
	m.Partition, m.Epoch = partition, epoch
	return m
}

func upsertM(seq uint64, id string, rev int64, view string, expires int64) Mutation {
	sig := json.RawMessage(`{"episode_id":"` + id + `","revision":` + itoa(rev) + `}`)
	return Mutation{
		StreamSeq: seq, EpisodeID: id, Revision: rev, View: view, ExpiresAtMS: expires, Signal: sig,
		Change: json.RawMessage(`{"type":"signal.upsert.v1","epoch":"e","signal":` + string(sig) + `}`),
	}
}

func withdrawM(seq uint64, id string, rev int64) Mutation {
	return Mutation{
		StreamSeq: seq, EpisodeID: id, Revision: rev, Withdraw: true,
		Change: json.RawMessage(`{"type":"signal.withdraw.v1","episode_id":"` + id + `","revision":` + itoa(rev) + `}`),
	}
}

func itoa(v int64) string { b, _ := json.Marshal(v); return string(b) }

// behaviour is the table both stores must satisfy.
func behaviour(t *testing.T, s store) {
	t.Helper()
	ctx := context.Background()
	const p, e = "p", int64(7)
	if res, err := s.Raise(ctx, EpochMarker{StreamSeq: 1, Partition: p, Epoch: e, AtMS: 1}); err != nil || res.Outcome != Raised {
		t.Fatalf("marker: %+v %v", res, err)
	}
	steps := []struct {
		name string
		m    Mutation
		want Outcome
		gap  bool
	}{
		{"open episode a in view A", upsertM(2, "a", 1, "A", 5000), Applied, false},
		{"open episode b in view B", upsertM(3, "b", 1, "B", 5000), Applied, false},
		{"redelivered stream sequence", upsertM(3, "b", 1, "B", 5000), Duplicate, false},
		{"newer revision of a", upsertM(4, "a", 3, "A", 6000), Applied, false},
		{"older revision of a is fenced", upsertM(5, "a", 2, "A", 6000), Fenced, false},
		{"withdraw a", withdrawM(6, "a", 4), Applied, false},
		{"upsert after withdrawal never resurrects", upsertM(7, "a", 4, "A", 9000), Fenced, false},
		{"withdraw of unknown episode moves only the fence", withdrawM(8, "zzz", 2), Inactive, false},
		{"skipped stream sequence reports a gap", upsertM(11, "c", 1, "A", 7000), Applied, true},
		{"recreated stream: lower sequence reports a gap, fence still applies", upsertM(1, "c", 1, "A", 7000), Fenced, true},
		{"recreated stream continues in order", upsertM(2, "zz", 1, "Z", 7000), Applied, false},
	}
	for _, step := range steps {
		res, err := s.Apply(ctx, step.m.in(p, e))
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if res.Outcome != step.want || res.StreamGap != step.gap {
			t.Fatalf("%s: outcome %v gap %v, want %v gap %v", step.name, res.Outcome, res.StreamGap, step.want, step.gap)
		}
	}
	st, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Gseq != 6 || st.Cursors["A"] != 4 || st.Cursors["B"] != 1 || st.Cursors["Z"] != 1 {
		t.Fatalf("gseq %d cursors %v, want 6, A=4, B=1, Z=1", st.Gseq, st.Cursors)
	}
	delete(st.Active, "zz")
	if len(st.Active) != 2 || st.Active["b"].View != "B" || st.Active["c"].ExpiresAtMS != 7000 {
		t.Fatalf("active %v", st.Active)
	}
	entries, err := s.Tail(ctx, 2, 10*time.Millisecond)
	if err != nil || len(entries) != 4 {
		t.Fatalf("tail after 2: %d entries, %v", len(entries), err)
	}
	if e := entries[1]; e.Gseq != 4 || e.View != "A" || e.Cursor != 3 || e.Item != nil || e.Episode != "a" {
		t.Fatalf("withdrawal entry %+v", e)
	}
	if e := entries[2]; e.Item == nil || e.Item.ExpiresAtMS != 7000 || string(e.Item.Signal) != `{"episode_id":"c","revision":1}` {
		t.Fatalf("upsert entry %+v", e)
	}
	epoch, gseq, err := s.Head(ctx)
	if err != nil || epoch != st.Epoch || gseq != 6 {
		t.Fatalf("head %s %d %v", epoch, gseq, err)
	}
}

func TestMemoryBehaviour(t *testing.T) {
	behaviour(t, NewMemory("mem-1", 100))
}

// redisStore connects to ARB_TEST_REDIS_URL (a disposable, volatile Redis
// such as the qa-lifecycle stack) and flushes it.
func redisStore(t *testing.T) (*Redis, *redis.Client) {
	t.Helper()
	url := os.Getenv("ARB_TEST_REDIS_URL")
	if url == "" {
		t.Skip("ARB_TEST_REDIS_URL not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rdb.FlushDB(context.Background()).Err(); err != nil {
			t.Error(err)
		}
		rdb.Close()
	})
	s, err := NewRedis(rdb, RedisConfig{FenceTTL: time.Minute, LogLength: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return s, rdb
}

func TestRedisBehaviour(t *testing.T) {
	s, _ := redisStore(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, upsertM(1, "x", 1, "A", 1).in("p", 7)); !errors.Is(err, ErrNoEpoch) {
		t.Fatalf("apply without epoch: %v, want ErrNoEpoch", err)
	}
	if _, err := s.Apply(ctx, upsertM(1, "x", 1, "A", 1)); err == nil {
		t.Fatal("apply without a partition succeeded")
	}
	if _, created, err := s.EnsureEpoch(ctx); err != nil || !created {
		t.Fatalf("ensure epoch: created=%v %v", created, err)
	}
	if _, created, err := s.EnsureEpoch(ctx); err != nil || created {
		t.Fatalf("second ensure epoch: created=%v %v", created, err)
	}
	if err := s.CheckVolatile(ctx); err != nil {
		t.Fatalf("test Redis must be volatile: %v", err)
	}
	behaviour(t, s)
}

func TestRedisPruneRemovesOnlyExpired(t *testing.T) {
	s, _ := redisStore(t)
	ctx := context.Background()
	if _, _, err := s.EnsureEpoch(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Raise(ctx, EpochMarker{StreamSeq: 1, Partition: "p", Epoch: 7, AtMS: 1}); err != nil {
		t.Fatal(err)
	}
	for i, exp := range []int64{100, 200, 300} {
		if _, err := s.Apply(ctx, upsertM(uint64(i+2), string(rune('a'+i)), 1, "A", exp).in("p", 7)); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.Prune(ctx, 201, 10)
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v; want 2", n, err)
	}
	st, err := s.Snapshot(ctx)
	if err != nil || len(st.Active) != 1 || st.Gseq != 3 {
		t.Fatalf("after prune: %d active, gseq %d, %v", len(st.Active), st.Gseq, err)
	}
	// A withdrawal of a pruned episode only moves the fence.
	if res, err := s.Apply(ctx, withdrawM(5, "a", 2).in("p", 7)); err != nil || res.Outcome != Inactive {
		t.Fatalf("withdraw pruned: %+v %v", res, err)
	}
}

func runMirror(t *testing.T, src Source, buffer int, now func() int64) *Mirror {
	t.Helper()
	m := NewMirror(src, MirrorConfig{Block: 20 * time.Millisecond, Retry: 5 * time.Millisecond, SubscriberBuffer: buffer, Now: now})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for !m.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("mirror not ready")
		}
		time.Sleep(time.Millisecond)
	}
	return m
}

func nextFrame(t *testing.T, sub *Subscription) map[string]any {
	t.Helper()
	select {
	case raw, ok := <-sub.Frames():
		if !ok {
			t.Fatal("subscription closed")
		}
		var f map[string]any
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("no frame")
	}
	return nil
}

func TestMirrorSnapshotThenOrderedChangesOfOneView(t *testing.T) {
	mem := NewMemory("e1", 100)
	ctx := context.Background()
	mem.Apply(ctx, upsertM(0, "a", 1, "A", 9000))
	m := runMirror(t, mem, 16, func() int64 { return 0 })
	sub, ok := m.Subscribe("A", func() int64 { return 0 })
	if !ok {
		t.Fatal("subscribe")
	}
	defer sub.Close()
	if f := nextFrame(t, sub); f["type"] != "stream.snapshot.v1" || f["cursor"].(float64) != 1 || len(f["signals"].([]any)) != 1 {
		t.Fatalf("snapshot %v", f)
	}
	mem.Apply(ctx, upsertM(0, "b", 1, "B", 9000)) // other view: not delivered
	mem.Apply(ctx, withdrawM(0, "a", 2))
	if f := nextFrame(t, sub); f["type"] != "stream.change.v1" || f["cursor"].(float64) != 2 {
		t.Fatalf("change %v", f)
	}
}

// flaky wraps a source and replaces its log with an epoch change once.
type epochSwap struct {
	*Memory
	swapped *Memory
	swap    chan struct{}
}

func (e *epochSwap) cur() *Memory {
	select {
	case <-e.swap:
		return e.swapped
	default:
		return e.Memory
	}
}
func (e *epochSwap) Snapshot(ctx context.Context) (State, error) { return e.cur().Snapshot(ctx) }
func (e *epochSwap) Head(ctx context.Context) (string, int64, error) {
	return e.cur().Head(ctx)
}
func (e *epochSwap) Tail(ctx context.Context, after int64, block time.Duration) ([]Entry, error) {
	return e.cur().Tail(ctx, after, block)
}

func TestMirrorResynchronizesOnEpochChange(t *testing.T) {
	ctx := context.Background()
	old := NewMemory("old", 100)
	old.Apply(ctx, upsertM(0, "a", 1, "A", 9000))
	old.Apply(ctx, upsertM(0, "a", 2, "A", 9000))
	fresh := NewMemory("new", 100)
	fresh.Apply(ctx, upsertM(0, "b", 1, "A", 9000))
	src := &epochSwap{Memory: old, swapped: fresh, swap: make(chan struct{})}
	m := runMirror(t, src, 16, func() int64 { return 0 })
	sub, _ := m.Subscribe("A", func() int64 { return 0 })
	defer sub.Close()
	if f := nextFrame(t, sub); f["epoch"] != "old" || f["cursor"].(float64) != 2 {
		t.Fatalf("first snapshot %v", f)
	}
	close(src.swap) // the store restarts empty with a new epoch and a lower gseq
	f := nextFrame(t, sub)
	if f["type"] != "stream.snapshot.v1" || f["epoch"] != "new" || f["cursor"].(float64) != 1 {
		t.Fatalf("replacement snapshot %v", f)
	}
}

func TestMirrorDisconnectsSlowSubscriber(t *testing.T) {
	mem := NewMemory("e1", 100)
	m := runMirror(t, mem, 2, func() int64 { return 0 })
	sub, _ := m.Subscribe("A", func() int64 { return 0 })
	for i := int64(1); i <= 5; i++ {
		mem.Apply(context.Background(), upsertM(0, "a", i, "A", 9000))
	}
	// Read nothing until the mirror has fanned out every change: the
	// snapshot and five changes cannot fit a buffer of two.
	for {
		var snap Snapshot
		frame, _ := m.View("A", 0)
		if err := json.Unmarshal(frame, &snap); err == nil && snap.Cursor == 5 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-sub.Frames():
			if !ok {
				sub.Close() // idempotent after the mirror closed it
				return
			}
		case <-deadline:
			t.Fatal("slow subscriber was not disconnected")
		}
	}
}

func TestMirrorHidesExpiredSignals(t *testing.T) {
	mem := NewMemory("e1", 100)
	mem.Apply(context.Background(), upsertM(0, "a", 1, "A", 100))
	now := int64(100)
	m := runMirror(t, mem, 4, func() int64 { return now })
	if frame, _ := m.View("A", 100); !json.Valid(frame) || len(decodeSignals(t, frame)) != 1 {
		t.Fatalf("at expiry %s", frame)
	}
	if frame, _ := m.View("A", 101); len(decodeSignals(t, frame)) != 0 {
		t.Fatalf("after expiry %s", frame)
	}
}

func decodeSignals(t *testing.T, frame []byte) []json.RawMessage {
	var snap Snapshot
	if err := json.Unmarshal(frame, &snap); err != nil {
		t.Fatal(err)
	}
	return snap.Signals
}
