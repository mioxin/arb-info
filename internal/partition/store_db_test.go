package partition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// testStore connects to ARB_TEST_POSTGRES_DSN (a disposable, migrated
// database) and returns a unique prefix: the tests only touch their own
// partitions, instances and sessions, and remove them afterwards. The
// handover audit is append-only for the application role and keeps its
// rows.
func testStore(t *testing.T) (*Store, *pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("ARB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ARB_TEST_POSTGRES_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("t%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `DELETE FROM arb.partition_assignments WHERE partition LIKE $1 || '%'`, prefix); err != nil {
			t.Error(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM arb.engine_sessions WHERE instance LIKE $1 || '%'`, prefix); err != nil {
			t.Error(err)
		}
		pool.Close()
	})
	return NewStore(pool), pool, prefix
}

func pgNowMS(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var ms int64
	if err := pool.QueryRow(context.Background(), `SELECT (extract(epoch FROM clock_timestamp()) * 1000)::bigint`).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return ms
}

func row(t *testing.T, s *Store, p string) Assignment {
	t.Helper()
	rows, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Partition == p {
			return r
		}
	}
	t.Fatalf("no row %s", p)
	return Assignment{}
}

func TestSeedIsIdempotentAndReportsAChangedFile(t *testing.T) {
	s, _, pre := testStore(t)
	ctx := context.Background()
	p, a, b := pre+"p", pre+"a", pre+"b"
	if diffs, err := s.Seed(ctx, map[string]string{p: a}); err != nil || hasDiff(diffs, pre) {
		t.Fatalf("first seed: %v %v", diffs, err)
	}
	before := row(t, s, p)
	if diffs, err := s.Seed(ctx, map[string]string{p: a}); err != nil || hasDiff(diffs, pre) || row(t, s, p) != before {
		t.Fatalf("repeat seed changed the row: %v %v", diffs, err)
	}
	diffs, err := s.Seed(ctx, map[string]string{p: b})
	if err != nil {
		t.Fatal(err)
	}
	if !containsDiff(diffs, Diff{Partition: p, File: b, Stored: a}) || row(t, s, p).Owner != a {
		t.Fatalf("changed file: diffs %v, owner %s", diffs, row(t, s, p).Owner)
	}
}

func hasDiff(diffs []Diff, prefix string) bool {
	for _, d := range diffs {
		if len(d.Partition) >= len(prefix) && d.Partition[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

func containsDiff(diffs []Diff, want Diff) bool {
	for _, d := range diffs {
		if d == want {
			return true
		}
	}
	return false
}

func TestEpochsFollowThePGClockAndNeverDecrease(t *testing.T) {
	s, pool, pre := testStore(t)
	ctx := context.Background()
	p, a, b := pre+"p", pre+"a", pre+"b"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat(ctx, pre+"sb", b); err != nil {
		t.Fatal(err)
	}
	last := row(t, s, p).Epoch
	step := func(name string, epoch int64, at int64) {
		t.Helper()
		if epoch <= last || epoch < at {
			t.Fatalf("%s: epoch %d after %d, PG clock %d", name, epoch, last, at)
		}
		last = epoch
	}
	at := pgNowMS(t, pool)
	c, ok, err := s.Claim(ctx, p, a, pre+"s1")
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	step("claim", c.Epoch, at)
	at = pgNowMS(t, pool)
	e, err := s.Handover(ctx, p, a, b, false)
	if err != nil {
		t.Fatal(err)
	}
	step("handover", e, at)
	at = pgNowMS(t, pool)
	e, ok, err = s.Adopt(ctx, p, b, pre+"sb")
	if err != nil || !ok {
		t.Fatalf("adopt: %v %v", ok, err)
	}
	step("adopt", e, at)
	// An epoch already ahead of the clock still increases.
	if _, err := pool.Exec(ctx, `UPDATE arb.partition_assignments SET epoch = $2, session = NULL WHERE partition = $1`, p, at+3_600_000); err != nil {
		t.Fatal(err)
	}
	last = at + 3_600_000
	e, err = s.Bump(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if e != at+3_600_001 {
		t.Fatalf("bump ahead of the clock gave %d, want %d", e, at+3_600_001)
	}
	step("bump ahead of the clock", e, at)
}

func TestHandoverGuards(t *testing.T) {
	s, pool, pre := testStore(t)
	ctx := context.Background()
	p, a, b, c := pre+"p", pre+"a", pre+"b", pre+"c"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Handover(ctx, p, a, b, false); !errors.Is(err, ErrTargetSilent) {
		t.Fatalf("target without a heartbeat: %v", err)
	}
	if err := s.Heartbeat(ctx, pre+"sb", b); err != nil {
		t.Fatal(err)
	}
	// A target that polled, but longer ago than HandoverFreshness, is refused.
	if _, err := pool.Exec(ctx, `UPDATE arb.engine_sessions SET last_poll_at = clock_timestamp() - interval '6 seconds' WHERE session = $1`, pre+"sb"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Handover(ctx, p, a, b, false); !errors.Is(err, ErrTargetSilent) {
		t.Fatalf("stale target: %v", err)
	}
	if err := s.Heartbeat(ctx, pre+"sb", b); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"", a} {
		if _, err := s.Handover(ctx, p, a, to, true); !errors.Is(err, ErrBadHandover) {
			t.Fatalf("handover to %q: %v", to, err)
		}
	}
	if _, err := s.Handover(ctx, p, c, b, false); !errors.Is(err, ErrWrongOwner) {
		t.Fatalf("wrong from: %v", err)
	}
	if _, err := s.Handover(ctx, p, a, c, true); err != nil {
		t.Fatalf("forced handover to a silent target: %v", err)
	}
	if got := row(t, s, p); got.Owner != c || got.Session != "" {
		t.Fatalf("after handover: %+v", got)
	}
	if _, err := s.Bump(ctx, pre+"missing"); !errors.Is(err, ErrUnknownPartition) {
		t.Fatalf("bump of a missing partition: %v", err)
	}
	// The audit is append-only for the application role.
	var forced bool
	if err := pool.QueryRow(ctx, `SELECT forced FROM arb.partition_handovers WHERE partition = $1 ORDER BY id DESC LIMIT 1`, p).Scan(&forced); err != nil || !forced {
		t.Fatalf("audit row: forced=%v %v", forced, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE arb.partition_handovers SET forced = false WHERE partition = $1`, p); err == nil {
		t.Fatal("the application role rewrote the handover audit")
	}
}

func TestConcurrentHandoversHaveOneWinner(t *testing.T) {
	s, _, pre := testStore(t)
	ctx := context.Background()
	p, a := pre+"p", pre+"a"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			_, errs[i] = s.Handover(ctx, p, a, fmt.Sprintf("%sto%d", pre, i), true)
		})
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case !errors.Is(err, ErrWrongOwner):
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d handovers won, want 1", wins)
	}
}

// TestConcurrentSameNameClaimsChain starts several processes of one name
// at once: each claim serializes on the row lock, so the claims form one
// chain of replaced sessions with distinct epochs, and exactly one session
// still confirms.
func TestConcurrentSameNameClaimsChain(t *testing.T) {
	s, _, pre := testStore(t)
	ctx := context.Background()
	p, a := pre+"p", pre+"a"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	const n = 8
	claims := make([]Claim, n)
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			var ok bool
			claims[i], ok, errs[i] = s.Claim(ctx, p, a, fmt.Sprintf("%ss%d", pre, i))
			if errs[i] == nil && !ok {
				errs[i] = errors.New("claim not ok")
			}
		})
	}
	wg.Wait()
	epochs := map[int64]bool{}
	replacedBy := map[string]string{} // previous session -> its replacer
	for i, c := range claims {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if epochs[c.Epoch] {
			t.Fatalf("epoch %d issued twice", c.Epoch)
		}
		epochs[c.Epoch] = true
		session := fmt.Sprintf("%ss%d", pre, i)
		if _, dup := replacedBy[c.PreviousSession]; dup {
			t.Fatalf("session %q replaced twice", c.PreviousSession)
		}
		replacedBy[c.PreviousSession] = session
	}
	// Follow the chain from the free row: it must visit every session once.
	visited, cur := 0, ""
	for {
		next, ok := replacedBy[cur]
		if !ok {
			break
		}
		visited++
		cur = next
	}
	if visited != n {
		t.Fatalf("chain visits %d of %d sessions: %v", visited, n, replacedBy)
	}
	confirmed := 0
	for i, c := range claims {
		ok, err := s.Confirm(ctx, p, a, fmt.Sprintf("%ss%d", pre, i), c.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			confirmed++
			if fmt.Sprintf("%ss%d", pre, i) != cur {
				t.Fatal("a session other than the last in the chain confirms")
			}
		}
	}
	if confirmed != 1 {
		t.Fatalf("%d sessions confirm, want 1", confirmed)
	}
}

func TestSessionsNeverShareARow(t *testing.T) {
	s, _, pre := testStore(t)
	ctx := context.Background()
	p, a := pre+"p", pre+"a"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	first, ok, err := s.Claim(ctx, p, a, pre+"s1")
	if err != nil || !ok || first.PreviousSession != "" {
		t.Fatalf("first claim: %+v %v %v", first, ok, err)
	}
	// A retried claim of the same session reports no foreign session.
	if again, ok, err := s.Claim(ctx, p, a, pre+"s1"); err != nil || !ok || again.PreviousSession != "" || again.Epoch <= first.Epoch {
		t.Fatalf("retried claim: %+v %v %v", again, ok, err)
	} else {
		first = again
	}
	// A second process of the same name takes the row over.
	second, ok, err := s.Claim(ctx, p, a, pre+"s2")
	if err != nil || !ok || second.PreviousSession != pre+"s1" || second.Epoch <= first.Epoch {
		t.Fatalf("second claim: %+v %v %v", second, ok, err)
	}
	if ok, _ := s.Confirm(ctx, p, a, pre+"s1", first.Epoch); ok {
		t.Fatal("the replaced session still confirms")
	}
	if ok, err := s.Confirm(ctx, p, a, pre+"s2", second.Epoch); err != nil || !ok {
		t.Fatalf("the current session does not confirm: %v", err)
	}
	if ok, _ := s.Confirm(ctx, p, a, pre+"s2", first.Epoch); ok {
		t.Fatal("an old epoch confirms")
	}
	// Adopt never takes a row a live foreign session holds.
	if _, ok, err := s.Adopt(ctx, p, a, pre+"s1"); err != nil || ok {
		t.Fatalf("adopt of a held row: %v %v", ok, err)
	}
	// Only another instance's claim of a row it does not own fails.
	if _, ok, err := s.Claim(ctx, p, pre+"other", pre+"s3"); err != nil || ok {
		t.Fatalf("foreign claim: %v %v", ok, err)
	}
	// The replaced session's release is a no-op; the holder's frees it.
	if n, err := s.Release(ctx, pre+"s1"); err != nil || n != 0 {
		t.Fatalf("stale release freed %d rows: %v", n, err)
	}
	if n, err := s.Release(ctx, pre+"s2"); err != nil || n != 1 {
		t.Fatalf("release freed %d rows: %v", n, err)
	}
	if _, ok, err := s.Adopt(ctx, p, a, pre+"s1"); err != nil || !ok {
		t.Fatalf("adopt after release: %v %v", ok, err)
	}
}

func TestHeartbeatAges(t *testing.T) {
	s, pool, pre := testStore(t)
	ctx := context.Background()
	if _, ok, err := s.SessionAge(ctx, pre+"never"); err != nil || ok {
		t.Fatalf("unknown session: %v %v", ok, err)
	}
	if err := s.Heartbeat(ctx, pre+"s", pre+"a"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE arb.engine_sessions SET last_poll_at = clock_timestamp() - interval '30 seconds' WHERE session = $1`, pre+"s"); err != nil {
		t.Fatal(err)
	}
	age, ok, err := s.SessionAge(ctx, pre+"s")
	if err != nil || !ok || age < 30*time.Second || age > 40*time.Second {
		t.Fatalf("session age %v %v %v", age, ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE arb.engine_sessions SET last_poll_at = clock_timestamp() - interval '2 days' WHERE session = $1`, pre+"s"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneSessions(ctx); err != nil || n < 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if _, ok, _ := s.SessionAge(ctx, pre+"s"); ok {
		t.Fatal("pruned session still has an age")
	}
}
