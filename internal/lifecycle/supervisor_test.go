package lifecycle

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/partition"
)

var errDown = errors.New("postgres down")

type row struct {
	owner, session, previous string
	epoch                    int64
}

type beat struct {
	at      time.Time
	pulling bool
}

// fakeStore keeps the ownership rows and heartbeats in memory; the test's
// clock is the database clock.
type fakeStore struct {
	now       *time.Time
	rows      map[string]*row
	beats     map[string]beat
	epoch     int64
	down      bool
	ownedDown bool  // Owned fails while the rest works
	clearDown int   // ClearDisplaced fails this many times
	confirm   *bool // overrides Confirm when set
}

func newFakeStore(now *time.Time, rows map[string]string) *fakeStore {
	s := &fakeStore{now: now, rows: map[string]*row{}, beats: map[string]beat{}, epoch: 100}
	for p, owner := range rows {
		s.rows[p] = &row{owner: owner, epoch: 1}
	}
	return s
}

func (s *fakeStore) next() int64 { s.epoch++; return s.epoch }

func (s *fakeStore) Heartbeat(_ context.Context, session, _ string, pulling bool) error {
	if s.down {
		return errDown
	}
	s.beats[session] = beat{at: *s.now, pulling: pulling}
	return nil
}

func (s *fakeStore) Owned(_ context.Context, instance string) ([]partition.Held, error) {
	if s.down || s.ownedDown {
		return nil, errDown
	}
	var out []partition.Held
	for p, r := range s.rows {
		if r.owner == instance {
			out = append(out, partition.Held{Partition: p, Session: r.session, Epoch: r.epoch})
		}
	}
	return out, nil
}

// take mirrors ClaimAssignment/AdoptAssignment: previous_session keeps the
// oldest session not yet proven stopped.
func (s *fakeStore) take(p, session string, prev string) partition.Claim {
	r := s.rows[p]
	if prev == session {
		prev = ""
	}
	r.session, r.previous, r.epoch = session, prev, s.next()
	return partition.Claim{Epoch: r.epoch, PreviousSession: prev, At: *s.now}
}

func (s *fakeStore) Claim(_ context.Context, p, instance, session string) (partition.Claim, bool, error) {
	if s.down {
		return partition.Claim{}, false, errDown
	}
	r := s.rows[p]
	if r == nil || r.owner != instance {
		return partition.Claim{}, false, nil
	}
	prev := r.previous
	if prev == "" {
		prev = r.session
	}
	return s.take(p, session, prev), true, nil
}

func (s *fakeStore) Adopt(_ context.Context, p, instance, session string) (partition.Claim, bool, error) {
	if s.down {
		return partition.Claim{}, false, errDown
	}
	r := s.rows[p]
	if r == nil || r.owner != instance || r.session != "" {
		return partition.Claim{}, false, nil
	}
	return s.take(p, session, r.previous), true, nil
}

func (s *fakeStore) Confirm(_ context.Context, p, instance, session string, epoch int64) (bool, error) {
	if s.down {
		return false, errDown
	}
	if s.confirm != nil {
		return *s.confirm, nil
	}
	r := s.rows[p]
	return r != nil && r.owner == instance && r.session == session && r.epoch == epoch, nil
}

func (s *fakeStore) SessionState(_ context.Context, session string) (partition.SessionState, bool, error) {
	if s.down {
		return partition.SessionState{}, false, errDown
	}
	b, ok := s.beats[session]
	return partition.SessionState{LastPoll: b.at, Pulling: b.pulling, Age: s.now.Sub(b.at)}, ok, nil
}

func (s *fakeStore) Release(_ context.Context, session string) (int64, error) {
	var n int64
	for _, r := range s.rows {
		if r.session == session {
			r.session, n = "", n+1
		}
	}
	return n, nil
}

func (s *fakeStore) PruneSessions(context.Context) (int64, error) { return 0, nil }

func (s *fakeStore) ClearDisplaced(_ context.Context, p, session string) error {
	if s.clearDown > 0 {
		s.clearDown--
		return errDown
	}
	if r := s.rows[p]; r != nil && r.session == session {
		r.previous = ""
	}
	return nil
}

// handover moves a row as partitionctl does.
func (s *fakeStore) handover(p, to string) {
	r := s.rows[p]
	if r.previous == "" {
		r.previous = r.session
	}
	r.owner, r.session, r.epoch = to, "", s.next()
}

// fakeServant records what one process runs; its consumer lease runs on
// the test clock.
type fakeServant struct {
	now        *time.Time
	started    map[string]int64
	log        []string
	consumers  bool
	leaseUntil time.Time
	failStart  bool
}

func (f *fakeServant) StartPartition(_ context.Context, p string, epoch int64) error {
	if f.failStart {
		return errors.New("marker not published")
	}
	f.started[p] = epoch
	f.log = append(f.log, "start "+p)
	return nil
}

func (f *fakeServant) StopPartition(_ context.Context, p string) {
	delete(f.started, p)
	f.log = append(f.log, "stop "+p)
}

func (f *fakeServant) RefreshPartition(_ context.Context, p string, _ int64) error {
	f.log = append(f.log, "refresh "+p)
	return nil
}

func (f *fakeServant) StartConsumers(_ context.Context, lease time.Duration) bool {
	f.consumers, f.leaseUntil = true, f.now.Add(lease)
	f.log = append(f.log, "start consumers")
	return true
}

func (f *fakeServant) RenewConsumers(lease time.Duration) bool {
	if !f.ConsumersPulling() {
		return false
	}
	f.leaseUntil = f.now.Add(lease)
	return true
}

func (f *fakeServant) ConsumersPulling() bool {
	return f.consumers && !f.now.After(f.leaseUntil)
}

func (f *fakeServant) StopConsumers() {
	f.consumers = false
	f.log = append(f.log, "stop consumers")
}

type harness struct {
	now   time.Time
	store *fakeStore
	serv  *fakeServant
	sup   *Supervisor
}

func newHarness(t *testing.T, session string, rows map[string]string) *harness {
	t.Helper()
	h := &harness{now: time.UnixMilli(1_000_000)}
	h.store = newFakeStore(&h.now, rows)
	h.sup, h.serv = h.process("a", session)
	return h
}

// process builds the supervisor of another process over the same store.
func (h *harness) process(instance, session string) (*Supervisor, *fakeServant) {
	serv := &fakeServant{now: &h.now, started: map[string]int64{}}
	return NewSupervisor(SupervisorConfig{
		Instance: instance, Session: session, Store: h.store, Servant: serv,
		Poll: time.Second, Grace: 60 * time.Second, AttemptTimeout: 10 * time.Second,
		QueryTimeout: time.Second, Now: func() time.Time { return h.now },
	}), serv
}

func (h *harness) tick(s *Supervisor) {
	h.now = h.now.Add(time.Second)
	s.poll(context.Background())
}

func TestFirstPollClaimsStartsAndBecomesReady(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p1": "a", "p2": "a", partition.Consumers: "a", "q": "b"})
	if h.sup.Ready() {
		t.Fatal("ready before the first poll")
	}
	h.tick(h.sup)
	if len(h.serv.started) != 2 || !h.serv.consumers {
		t.Fatalf("started %v consumers %v, want p1, p2 and the consumers", h.serv.started, h.serv.consumers)
	}
	if h.serv.started["p1"] != h.store.rows["p1"].epoch {
		t.Fatal("partition started at an epoch other than the claimed one")
	}
	if h.store.rows["q"].session != "" {
		t.Fatal("claimed a row of another instance")
	}
	if b := h.store.beats["s1"]; !b.pulling {
		t.Fatal("the heartbeat after the poll does not report the pull")
	}
	if !h.sup.Ready() {
		t.Fatalf("not ready: %+v", h.sup.Status())
	}
}

func TestNoClaimBeforeAHeartbeat(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a"})
	h.store.down = true
	h.tick(h.sup)
	h.store.down = false
	h.store.ownedDown = true
	h.tick(h.sup) // the heartbeat works now, the read does not
	if h.store.rows["p"].session != "" {
		t.Fatal("claimed without reading the rows")
	}
	h.store.ownedDown = false
	h.tick(h.sup)
	if h.store.rows["p"].session != "s1" {
		t.Fatal("did not claim once the store was back")
	}
}

func TestStartFailureRetriesAtTheSameEpochAndStaysUnready(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a"})
	h.serv.failStart = true
	h.tick(h.sup)
	epoch := h.store.rows["p"].epoch
	if h.sup.Ready() {
		t.Fatal("ready with an unstarted partition")
	}
	h.serv.failStart = false
	h.tick(h.sup)
	if got := h.serv.started["p"]; got != epoch || !h.sup.Ready() {
		t.Fatalf("started at %d (want %d), ready %v", got, epoch, h.sup.Ready())
	}
}

func TestMismatchStopsAndAdoptTakesAFreeRow(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a", "r": "b"})
	h.tick(h.sup)
	h.store.handover("p", "b")
	h.tick(h.sup)
	if _, ok := h.serv.started["p"]; ok {
		t.Fatal("still serving a partition handed over")
	}
	h.store.handover("r", "a")
	h.tick(h.sup)
	if h.serv.started["r"] != h.store.rows["r"].epoch || h.store.rows["r"].session != "s1" {
		t.Fatalf("handed-over row not adopted: %+v", h.store.rows["r"])
	}
}

func TestAForeignSessionIsNeverAdoptedAfterStart(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a"})
	h.tick(h.sup)
	newer, _ := h.process("a", "s2") // a newer process of the same name
	h.tick(newer)
	h.tick(h.sup)
	if st := h.sup.Status(); len(st.Rows) != 0 {
		t.Fatalf("old session still holds %+v", st.Rows)
	}
	h.tick(h.sup)
	if h.store.rows["p"].session != "s2" {
		t.Fatal("the old session took the row back")
	}
}

func TestConfirmMismatchWithholdsTheMarker(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a"})
	no := false
	h.store.confirm = &no
	h.tick(h.sup)
	if len(h.serv.started) != 0 || len(h.sup.Status().Rows) != 0 {
		t.Fatalf("started without a confirmation: %v", h.serv.log)
	}
}

func TestRefreshConfirmsEachPartitionFirst(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a", partition.Consumers: "a"})
	h.tick(h.sup)
	h.sup.refreshAll(context.Background())
	if !slices.Contains(h.serv.log, "refresh p") || slices.Contains(h.serv.log, "refresh "+partition.Consumers) {
		t.Fatalf("refresh log %v", h.serv.log)
	}
	h.serv.log = nil
	h.store.down = true // cut off from PostgreSQL: no re-assertion
	h.sup.refreshAll(context.Background())
	if len(h.serv.log) != 0 {
		t.Fatalf("refreshed without a confirmation: %v", h.serv.log)
	}
}

func TestGraceSelfFenceAndReclaim(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a", partition.Consumers: "a"})
	h.tick(h.sup)
	first := h.serv.started["p"]
	h.store.down = true
	for range 59 {
		h.tick(h.sup)
	}
	if len(h.serv.started) != 1 || !h.serv.ConsumersPulling() {
		t.Fatal("stopped before the grace expired")
	}
	h.tick(h.sup)
	if len(h.serv.started) != 0 || h.serv.consumers {
		t.Fatalf("still serving after the grace: %v", h.serv.log)
	}
	if st := h.sup.Status(); st.Ready || !st.Fenced {
		t.Fatalf("status after the grace %+v", st)
	}
	h.store.down = false
	h.tick(h.sup)
	if got := h.serv.started["p"]; got <= first || !h.serv.consumers || !h.sup.Ready() {
		t.Fatalf("re-claim at %d (first %d), consumers %v, ready %v", got, first, h.serv.consumers, h.sup.Ready())
	}
}

func TestExpiredConsumerLeaseIsClaimedAgain(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	h.now = h.now.Add(61 * time.Second) // the loop stalled past the lease
	if h.serv.ConsumersPulling() {
		t.Fatal("the lease did not end the pull")
	}
	h.sup.poll(context.Background())
	if len(h.sup.Status().Rows) != 0 {
		t.Fatal("kept a consumer row whose pull ended")
	}
	h.tick(h.sup)
	if !h.serv.ConsumersPulling() {
		t.Fatal("did not claim the consumer role again")
	}
}

// takeover runs a second process "new" of instance owner next to "old".
func takeover(h *harness, owner string) (*Supervisor, *fakeServant) {
	return h.process(owner, "new")
}

func TestConsumerTakeoverFromALiveHolderWaitsUntilItReportsTheStop(t *testing.T) {
	h := newHarness(t, "old", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	newer, newServ := takeover(h, "a")
	h.tick(newer) // claims the role from the live "old" session
	if newServ.consumers {
		t.Fatal("pulled right after taking the role from a live holder")
	}
	h.tick(newer)
	if newServ.consumers {
		t.Fatal("pulled before the old holder polled")
	}
	h.tick(h.sup) // old: reads the mismatch, stops, then heartbeats pulling=false
	if h.serv.consumers {
		t.Fatal("old holder still pulls")
	}
	h.tick(newer)
	if !newServ.consumers {
		t.Fatal("did not pull after the old holder reported the stop")
	}
}

func TestConsumerHandoverFromALiveHolderWaitsToo(t *testing.T) {
	h := newHarness(t, "old", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	newer, newServ := takeover(h, "b")
	h.tick(newer) // b has nothing yet
	h.store.handover(partition.Consumers, "b")
	h.tick(newer) // adopts the free row; "old" may still pull
	if newServ.consumers {
		t.Fatal("adopted consumers pulled while the displaced holder may still pull")
	}
	h.tick(h.sup)
	h.tick(newer)
	if !newServ.consumers {
		t.Fatal("did not pull after the displaced holder reported the stop")
	}
}

func TestAHolderWhoseReadFailsReportsNothing(t *testing.T) {
	h := newHarness(t, "old", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	newer, newServ := takeover(h, "a")
	h.tick(newer)
	h.store.ownedDown = true
	h.tick(h.sup) // its read fails: no heartbeat, serve rule not applied
	h.store.ownedDown = false
	h.tick(newer)
	if newServ.consumers {
		t.Fatal("pulled although the old holder never read the claim")
	}
}

func TestConsumerTakeoverFromACutOffHolderWaitsForItsLease(t *testing.T) {
	h := newHarness(t, "old", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	last := h.now // "old" never polls again
	newer, newServ := takeover(h, "a")
	for range 100 {
		h.tick(newer)
		if newServ.consumers {
			break
		}
	}
	if wait := h.now.Sub(last); !newServ.consumers || wait < 71*time.Second {
		t.Fatalf("pulled %v after the holder's last heartbeat (pulling %v), want at least 71s", wait, newServ.consumers)
	}
}

func TestShutdownReportsTheStopAndFreesOnlyOwnRows(t *testing.T) {
	h := newHarness(t, "s1", map[string]string{"p": "a", "q": "a", partition.Consumers: "a"})
	h.tick(h.sup)
	newer, newServ := takeover(h, "a")
	h.tick(newer) // takes every row from the live s1 during a rolling update
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.now = h.now.Add(time.Second)
	h.sup.Run(ctx)
	if b := h.store.beats["s1"]; b.pulling || !b.at.Equal(h.now) {
		t.Fatalf("final heartbeat %+v", b)
	}
	h.tick(newer)
	if !newServ.consumers {
		t.Fatal("the next holder still waits after a clean shutdown")
	}
	h.store.rows["q"].session = "s1"
	if err := h.sup.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.store.rows["p"].session != "new" || h.store.rows["q"].session != "" {
		t.Fatalf("rows after shutdown %+v %+v", h.store.rows["p"], h.store.rows["q"])
	}
}

// TestAWaitingTakerThatLeavesKeepsTheDisplacedSession covers a second
// displacement inside the wait: the holder handed the role over to S, S
// left (clean shutdown) before the old holder proved it stopped, and the
// next taker must still wait for the old holder, not for S.
func TestAWaitingTakerThatLeavesKeepsTheDisplacedSession(t *testing.T) {
	h := newHarness(t, "old", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	waiting, waitingServ := h.process("b", "s")
	h.tick(waiting)
	h.store.handover(partition.Consumers, "b")
	h.tick(waiting) // adopts and waits for "old"
	if waitingServ.consumers {
		t.Fatal("pulled before the displaced holder stopped")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waiting.Run(ctx)
	if err := waiting.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, nextServ := h.process("b", "next")
	h.tick(next)
	if nextServ.consumers {
		t.Fatal("the next taker did not wait for the original holder")
	}
	h.tick(h.sup) // "old" reports the stop
	h.tick(next)
	if !nextServ.consumers || h.store.rows[partition.Consumers].previous != "" {
		t.Fatalf("pulling %v, displaced %q", nextServ.consumers, h.store.rows[partition.Consumers].previous)
	}
}

func TestPullStartsOnlyAfterTheDisplacedSessionIsCleared(t *testing.T) {
	h := newHarness(t, "old", map[string]string{partition.Consumers: "a"})
	h.tick(h.sup)
	newer, newServ := takeover(h, "a")
	h.tick(newer)
	h.tick(h.sup) // "old" reports the stop
	h.store.clearDown = 1
	h.tick(newer)
	if newServ.consumers {
		t.Fatal("pulled while the displaced session is still recorded")
	}
	h.tick(newer)
	if !newServ.consumers || h.store.rows[partition.Consumers].previous != "" {
		t.Fatalf("pulling %v, displaced %q", newServ.consumers, h.store.rows[partition.Consumers].previous)
	}
	h.store.handover(partition.Consumers, "b")
	if got := h.store.rows[partition.Consumers].previous; got != "new" {
		t.Fatalf("a handover after the start displaces %q, want the pulling session", got)
	}
}
