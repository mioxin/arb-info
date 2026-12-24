package partition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testPool connects to a disposable, migrated database with the login in
// the given variable.
func testPool(t *testing.T, variable string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(variable)
	if dsn == "" {
		t.Skipf("%s not set", variable)
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// testStore returns the store of an engine and a unique prefix: the tests
// only touch their own partitions, instances and sessions, and remove them
// afterwards. The handover audit is append-only and keeps its rows.
func testStore(t *testing.T) (*Store, *pgxpool.Pool, string) {
	t.Helper()
	pool, admin := testPool(t, "ARB_TEST_ENGINE_DSN"), testPool(t, "ARB_TEST_POSTGRES_ADMIN_DSN")
	prefix := fmt.Sprintf("t%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := admin.Exec(ctx, `DELETE FROM arb.partition_assignments WHERE partition LIKE $1 || '%'`, prefix); err != nil {
			t.Error(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM arb.engine_sessions WHERE instance LIKE $1 || '%'`, prefix); err != nil {
			t.Error(err)
		}
	})
	return NewStore(pool), pool, prefix
}

// operatorStore returns the store as partitionctl uses it.
func operatorStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(testPool(t, "ARB_TEST_OPERATOR_DSN"))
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
	op := operatorStore(t)
	ctx := context.Background()
	p, a, b := pre+"p", pre+"a", pre+"b"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat(ctx, pre+"sb", b, false); err != nil {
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
	e, err := op.Handover(ctx, p, a, b, false)
	if err != nil {
		t.Fatal(err)
	}
	step("handover", e, at)
	at = pgNowMS(t, pool)
	c, ok, err = s.Adopt(ctx, p, b, pre+"sb")
	if err != nil || !ok {
		t.Fatalf("adopt: %v %v", ok, err)
	}
	step("adopt", c.Epoch, at)
	// An epoch already ahead of the clock still increases.
	if _, err := pool.Exec(ctx, `UPDATE arb.partition_assignments SET epoch = $2, session = NULL WHERE partition = $1`, p, at+3_600_000); err != nil {
		t.Fatal(err)
	}
	last = at + 3_600_000
	e, err = op.Bump(ctx, p)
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
	op := operatorStore(t)
	ctx := context.Background()
	p, a, b, c := pre+"p", pre+"a", pre+"b", pre+"c"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Handover(ctx, p, a, b, false); !errors.Is(err, ErrTargetSilent) {
		t.Fatalf("target without a heartbeat: %v", err)
	}
	if err := s.Heartbeat(ctx, pre+"sb", b, false); err != nil {
		t.Fatal(err)
	}
	// A target that polled, but longer ago than HandoverFreshness, is refused.
	if _, err := pool.Exec(ctx, `UPDATE arb.engine_sessions SET last_poll_at = clock_timestamp() - interval '6 seconds' WHERE session = $1`, pre+"sb"); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Handover(ctx, p, a, b, false); !errors.Is(err, ErrTargetSilent) {
		t.Fatalf("stale target: %v", err)
	}
	if err := s.Heartbeat(ctx, pre+"sb", b, false); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"", a} {
		if _, err := op.Handover(ctx, p, a, to, true); !errors.Is(err, ErrBadHandover) {
			t.Fatalf("handover to %q: %v", to, err)
		}
	}
	if _, err := op.Handover(ctx, p, c, b, false); !errors.Is(err, ErrWrongOwner) {
		t.Fatalf("wrong from: %v", err)
	}
	if _, err := op.Handover(ctx, p, a, c, true); err != nil {
		t.Fatalf("forced handover to a silent target: %v", err)
	}
	if got := row(t, s, p); got.Owner != c || got.Session != "" {
		t.Fatalf("after handover: %+v", got)
	}
	if _, err := op.Bump(ctx, pre+"missing"); !errors.Is(err, ErrUnknownPartition) {
		t.Fatalf("bump of a missing partition: %v", err)
	}
	if _, err := op.Bump(ctx, p); err != nil {
		t.Fatal(err)
	}
	// The audit names the operator role for both.
	var audit string
	if err := testPool(t, "ARB_TEST_POSTGRES_ADMIN_DSN").QueryRow(ctx, `
		SELECT string_agg(format('%s forced=%s by %s', action, forced, recorded_by), ', ' ORDER BY id)
		FROM arb.partition_handovers WHERE partition = $1`, p).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if want := "handover forced=t by arb_operator, bump forced=f by arb_operator"; audit != want {
		t.Fatalf("audit %q, want %q", audit, want)
	}
}

// TestRepairOfEpochAtTheMaximum follows the repair in db/privileges.md: an
// engine can set the highest epoch the table accepts, and then neither a
// claim nor partitionctl works until an operator lowers it.
func TestRepairOfEpochAtTheMaximum(t *testing.T) {
	s, engine, pre := testStore(t)
	op := operatorStore(t)
	ctx := context.Background()
	p, a, b := pre+"p", pre+"a", pre+"b"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Exec(ctx, `UPDATE arb.partition_assignments SET epoch = 999999999999999 WHERE partition = $1`, p); err != nil {
		t.Fatal(err)
	}
	_, bump := op.Bump(ctx, p)
	_, handover := op.Handover(ctx, p, a, b, true)
	_, _, claim := s.Claim(ctx, p, a, pre+"s")
	for name, err := range map[string]error{"bump": bump, "handover": handover, "claim": claim} {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Errorf("%s: got %v, want SQLSTATE 23514", name, err)
		}
	}
	if _, err := testPool(t, "ARB_TEST_OPERATOR_DSN").Exec(ctx,
		`UPDATE arb.partition_assignments SET epoch = 1 WHERE partition = $1`, p); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Bump(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Claim(ctx, p, a, pre+"s"); err != nil || !ok {
		t.Fatalf("claim after the repair: %v %v", ok, err)
	}
}

// TestEngineIsRefusedOperatorActions checks that an engine login can neither
// move a partition nor bump it through the store, and that a refused attempt
// leaves the row as it was.
func TestEngineIsRefusedOperatorActions(t *testing.T) {
	s, _, pre := testStore(t)
	ctx := context.Background()
	p, a := pre+"p", pre+"a"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	before := row(t, s, p)
	_, handover := s.Handover(ctx, p, a, pre+"b", true)
	_, bump := s.Bump(ctx, p) // the epoch changes in the transaction that fails on its audit row
	for name, err := range map[string]error{"handover": handover, "bump": bump} {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s: got %v, want SQLSTATE 42501", name, err)
		}
	}
	if after := row(t, s, p); after != before {
		t.Errorf("a refused action changed the row: %+v, was %+v", after, before)
	}
}

func TestConcurrentHandoversHaveOneWinner(t *testing.T) {
	s, _, pre := testStore(t)
	op := operatorStore(t)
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
			_, errs[i] = op.Handover(ctx, p, a, fmt.Sprintf("%sto%d", pre, i), true)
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
	// The claims serialize on the row: the first finds it free, and every
	// later one reports that first session, the oldest not yet proven
	// stopped (nobody cleared it). The last one, with the highest epoch,
	// is the only one that confirms.
	epochs := map[int64]bool{}
	first, last := "", -1
	for i, c := range claims {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if epochs[c.Epoch] {
			t.Fatalf("epoch %d issued twice", c.Epoch)
		}
		epochs[c.Epoch] = true
		if c.PreviousSession == "" {
			if first != "" {
				t.Fatal("two claims found the row free")
			}
			first = fmt.Sprintf("%ss%d", pre, i)
		}
		if last < 0 || c.Epoch > claims[last].Epoch {
			last = i
		}
	}
	for i, c := range claims {
		if c.PreviousSession != "" && c.PreviousSession != first {
			t.Fatalf("claim %d reports %q, want the first claimant %q", i, c.PreviousSession, first)
		}
	}
	confirmed := 0
	for i, c := range claims {
		ok, err := s.Confirm(ctx, p, a, fmt.Sprintf("%ss%d", pre, i), c.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			confirmed++
			if i != last {
				t.Fatal("a session other than the last claimant confirms")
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
	if _, ok, err := s.SessionState(ctx, pre+"never"); err != nil || ok {
		t.Fatalf("unknown session: %v %v", ok, err)
	}
	if err := s.Heartbeat(ctx, pre+"s", pre+"a", false); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE arb.engine_sessions SET last_poll_at = clock_timestamp() - interval '30 seconds' WHERE session = $1`, pre+"s"); err != nil {
		t.Fatal(err)
	}
	st, ok, err := s.SessionState(ctx, pre+"s")
	if err != nil || !ok || st.Age < 30*time.Second || st.Age > 40*time.Second || st.Pulling {
		t.Fatalf("session state %+v %v %v", st, ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE arb.engine_sessions SET last_poll_at = clock_timestamp() - interval '2 days' WHERE session = $1`, pre+"s"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneSessions(ctx); err != nil || n < 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if _, ok, _ := s.SessionState(ctx, pre+"s"); ok {
		t.Fatal("pruned session still has an age")
	}
}

// TestDisplacedSessionIsReported checks the state a consumer-role takeover
// waits on: a handover or bump remembers the session it displaced until a
// holder proved it stopped (ClearDisplaced), and a heartbeat reports the
// pull with a database time comparable to the claim's.
func TestDisplacedSessionIsReported(t *testing.T) {
	s, _, pre := testStore(t)
	op := operatorStore(t)
	ctx := context.Background()
	p, a, b := pre+"p", pre+"a", pre+"b"
	if _, err := s.Seed(ctx, map[string]string{p: a}); err != nil {
		t.Fatal(err)
	}
	for _, sess := range []string{pre + "sa", pre + "sb"} {
		if err := s.Heartbeat(ctx, sess, a, false); err != nil {
			t.Fatal(err)
		}
	}
	first, _, err := s.Claim(ctx, p, a, pre+"sa")
	if err != nil || first.PreviousSession != "" {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	if err := s.Heartbeat(ctx, pre+"sa", a, true); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Handover(ctx, p, a, b, true); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Bump(ctx, p); err != nil { // a bump keeps the displaced session
		t.Fatal(err)
	}
	adopted, ok, err := s.Adopt(ctx, p, b, pre+"sb")
	if err != nil || !ok || adopted.PreviousSession != pre+"sa" {
		t.Fatalf("adopt after handover: %+v %v %v", adopted, ok, err)
	}
	st, _, err := s.SessionState(ctx, pre+"sa")
	if err != nil || !st.Pulling || st.LastPoll.After(adopted.At) {
		t.Fatalf("state of the displaced session %+v %v (adopted at %v)", st, err, adopted.At)
	}
	if err := s.Heartbeat(ctx, pre+"sa", a, false); err != nil {
		t.Fatal(err)
	}
	if st, _, _ = s.SessionState(ctx, pre+"sa"); st.Pulling || !st.LastPoll.After(adopted.At) {
		t.Fatalf("stop report %+v (adopted at %v)", st, adopted.At)
	}
	// A taker that leaves before proving the stop keeps the displaced
	// session for the next taker.
	if _, err := s.Release(ctx, pre+"sb"); err != nil {
		t.Fatal(err)
	}
	if c, ok, err := s.Adopt(ctx, p, b, pre+"sb1"); err != nil || !ok || c.PreviousSession != pre+"sa" {
		t.Fatalf("adopt after the waiting taker left: %+v %v %v", c, ok, err)
	}
	// Once proven stopped it is cleared; a clean release then leaves nobody
	// to wait for.
	if err := s.ClearDisplaced(ctx, p, pre+"sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Release(ctx, pre+"sb1"); err != nil {
		t.Fatal(err)
	}
	if c, ok, err := s.Adopt(ctx, p, b, pre+"sb2"); err != nil || !ok || c.PreviousSession != "" {
		t.Fatalf("adopt after a clean release: %+v %v %v", c, ok, err)
	}
	// A bump of a served row displaces its session; the owner's claim sees it.
	if _, err := op.Bump(ctx, p); err != nil {
		t.Fatal(err)
	}
	if c, ok, err := s.Claim(ctx, p, b, pre+"sb3"); err != nil || !ok || c.PreviousSession != pre+"sb2" {
		t.Fatalf("claim after bump: %+v %v %v", c, ok, err)
	}
}
