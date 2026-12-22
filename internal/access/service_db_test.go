package access

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testService connects to ARB_TEST_POSTGRES_DSN, a disposable migrated
// database. Tests use fresh usernames, so they need no cleanup.
func testService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("ARB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ARB_TEST_POSTGRES_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return NewService(pool, Config{Argon2: cheap, HashSlots: 8, HashWait: 5 * time.Second}), pool
}

func name(prefix string) string { return prefix + "-" + strings.ToLower(rand.Text()[:10]) }

const password = "a long enough password"

func invite(t *testing.T, s *Service, role string, grants ...string) string {
	t.Helper()
	inv, err := s.CreateInvitation(t.Context(), pgtype.UUID{}, role, grants, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return inv.Token
}

func member(t *testing.T, s *Service, grants ...string) (string, Principal) {
	t.Helper()
	user := name("m")
	if _, err := s.Register(t.Context(), invite(t, s, RoleMember, grants...), user, password); err != nil {
		t.Fatal(err)
	}
	return user, login(t, s, user)
}

func login(t *testing.T, s *Service, user string) Principal {
	t.Helper()
	sess, err := s.Login(t.Context(), user, password)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Authenticate(t.Context(), KindSession, sess.Token)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRegisterConsumesInvitationOnce(t *testing.T) {
	s, _ := testService(t)
	tok := invite(t, s, RoleMember, GrantAPI, GrantBot)
	var wg sync.WaitGroup
	results := make([]error, 20)
	for i := range results {
		wg.Go(func() { _, results[i] = s.Register(t.Context(), tok, name("race"), password) })
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrInvitation):
			t.Errorf("loser error = %v, want ErrInvitation", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d registrations succeeded with one invitation", won)
	}
	if _, err := s.Register(t.Context(), tok, name("late"), password); !errors.Is(err, ErrInvitation) {
		t.Fatalf("replayed invitation: %v", err)
	}
}

func TestRegisterRejections(t *testing.T) {
	s, _ := testService(t)
	taken, _ := member(t, s)
	tok := invite(t, s, RoleMember)
	// A taken username rolls back and leaves the invitation usable.
	if _, err := s.Register(t.Context(), tok, taken, password); !errors.Is(err, ErrUsername) {
		t.Fatalf("taken username: %v", err)
	}
	for _, c := range []struct{ user, pass string }{{"x", password}, {"Bad Name", password}, {name("ok"), "short"}} {
		if _, err := s.Register(t.Context(), tok, c.user, c.pass); !errors.Is(err, ErrInvalid) {
			t.Errorf("register %q: %v, want ErrInvalid", c.user, err)
		}
	}
	if _, err := s.Register(t.Context(), "arbi_garbage", name("g"), password); !errors.Is(err, ErrInvitation) {
		t.Errorf("garbage invitation: %v", err)
	}
	if _, err := s.Register(t.Context(), tok, name("ok"), password); err != nil {
		t.Fatalf("invitation unusable after a rolled-back attempt: %v", err)
	}
	if _, err := s.CreateInvitation(t.Context(), pgtype.UUID{}, RoleMember, nil, MaxInvitationTTL+time.Second); !errors.Is(err, ErrInvalid) {
		t.Errorf("over-long invitation: %v", err)
	}
	if _, err := s.CreateInvitation(t.Context(), pgtype.UUID{}, RoleMember, []string{"root"}, time.Hour); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown grant: %v", err)
	}
}

func TestLoginAndLogout(t *testing.T) {
	s, _ := testService(t)
	user, p := member(t, s)
	if _, err := s.Login(t.Context(), name("nobody"), password); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unknown user: %v", err)
	}
	for range 12 {
		if _, err := s.Login(t.Context(), user, "a wrong password!"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("wrong password: %v", err)
		}
	}
	// Failures never lock the account: limiting them is per client.
	if _, err := s.Login(t.Context(), strings.ToUpper(user), password); err != nil {
		t.Fatalf("login after failures: %v", err)
	}
	if err := s.Logout(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	valid, err := s.StillValid(t.Context(), []pgtype.UUID{p.Credential}, nil)
	if err != nil || valid[p.Credential] {
		t.Fatalf("a logged-out session is still valid: %v", err)
	}
}

func TestKeysGrantsAndOwnership(t *testing.T) {
	s, pool := testService(t)
	_, a := member(t, s, GrantAPI)
	_, b := member(t, s, GrantAPI)
	_, c := member(t, s)

	if _, err := s.CreateKey(t.Context(), c, "k", []string{ScopeRead}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("key without the api grant: %v", err)
	}
	if _, err := s.CreateKey(t.Context(), a, "k", []string{"admin"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown scope: %v", err)
	}
	key, err := s.CreateKey(t.Context(), a, "reader", []string{ScopeRead, ScopeRead})
	if err != nil || !strings.HasPrefix(key.Secret, KeyPrefix) || len(key.Scopes) != 1 {
		t.Fatalf("create key: %+v %v", key, err)
	}
	pk, err := s.Authenticate(t.Context(), KindKey, key.Secret)
	if err != nil || pk.UserID != a.UserID || pk.HasScope(ScopeSettings) || !pk.HasScope(ScopeRead) {
		t.Fatalf("authenticate key: %+v %v", pk, err)
	}
	listed, err := s.ListKeys(t.Context(), a.UserID)
	if err != nil || len(listed) != 1 || listed[0].Secret != "" {
		t.Fatalf("list keys: %+v %v", listed, err)
	}

	// Another member cannot revoke or rotate it.
	if err := s.RevokeKey(t.Context(), b, key.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign revoke: %v", err)
	}
	if _, err := s.RotateKey(t.Context(), b, key.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign rotate: %v", err)
	}

	// Rotation retires the old secret.
	fresh, err := s.RotateKey(t.Context(), a, key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(t.Context(), KindKey, key.Secret); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("rotated-away key: %v", err)
	}
	pf, err := s.Authenticate(t.Context(), KindKey, fresh.Secret)
	if err != nil {
		t.Fatal(err)
	}

	// Removing the api grant ends open key streams; the session stream stays.
	valid, err := s.StillValid(t.Context(), []pgtype.UUID{a.Credential}, []pgtype.UUID{pf.Credential})
	if err != nil || !valid[pf.Credential] || !valid[a.Credential] {
		t.Fatalf("before grant removal: %v %v", valid, err)
	}
	if err := s.SetGrant(t.Context(), pgtype.UUID{}, a.UserID, GrantAPI, false); err != nil {
		t.Fatal(err)
	}
	valid, err = s.StillValid(t.Context(), []pgtype.UUID{a.Credential}, []pgtype.UUID{pf.Credential})
	if err != nil || valid[pf.Credential] || !valid[a.Credential] {
		t.Fatalf("after grant removal: %v %v", valid, err)
	}
	// Granting api again does not revive the keys: removal revoked them.
	for range 2 { // the second grant is a no-op and writes no audit row
		if err := s.SetGrant(t.Context(), pgtype.UUID{}, a.UserID, GrantAPI, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Authenticate(t.Context(), KindKey, fresh.Secret); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("key revived by a new api grant: %v", err)
	}
	var adds int
	if err := pool.QueryRow(t.Context(),
		`SELECT count(*) FROM arb.access_audit WHERE action = 'grant.add' AND target = $1`, a.UserID.String()).Scan(&adds); err != nil || adds != 1 {
		t.Fatalf("grant.add audit rows: %d %v", adds, err)
	}
	var revoked string
	if err := pool.QueryRow(t.Context(),
		`SELECT detail->>'keys_revoked' FROM arb.access_audit WHERE action = 'grant.remove' AND target = $1`, a.UserID.String()).Scan(&revoked); err != nil || revoked != "1" {
		t.Fatalf("grant.remove audit keys_revoked: %q %v", revoked, err)
	}
	if err := s.SetGrant(t.Context(), pgtype.UUID{}, a.UserID, "root", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown grant: %v", err)
	}
	if err := s.SetGrant(t.Context(), pgtype.UUID{}, pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, GrantAPI, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("grant to a missing user: %v", err)
	}

	// Disabling the owner ends every credential.
	if err := s.DisableUser(t.Context(), pgtype.UUID{}, a.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(t.Context(), KindSession, "arbs_"+strings.Repeat("A", 43)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unknown session: %v", err)
	}
	valid, err = s.StillValid(t.Context(), []pgtype.UUID{a.Credential}, nil)
	if err != nil || valid[a.Credential] {
		t.Fatalf("disabled user's session still valid: %v", err)
	}
}

func TestKeyLimit(t *testing.T) {
	s, _ := testService(t)
	s.cfg.MaxKeys = 2
	_, a := member(t, s, GrantAPI)
	for i := range 2 {
		if _, err := s.CreateKey(t.Context(), a, "k", []string{ScopeRead}); err != nil {
			t.Fatalf("key %d: %v", i+1, err)
		}
	}
	if _, err := s.CreateKey(t.Context(), a, "k", []string{ScopeRead}); !errors.Is(err, ErrLimit) {
		t.Fatalf("key over the limit: %v", err)
	}
}

func TestLastAdminCannotBeDisabled(t *testing.T) {
	s, pool := testService(t)
	userA := name("admin")
	if _, err := s.Register(t.Context(), invite(t, s, RoleAdmin), userA, password); err != nil {
		t.Fatal(err)
	}
	a := login(t, s, userA)
	// Make a the only active admin of this disposable database.
	if _, err := pool.Exec(t.Context(),
		`UPDATE arb.users SET disabled_at = now() WHERE role = 'admin' AND disabled_at IS NULL AND user_id <> $1`, a.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.DisableUser(t.Context(), a.UserID, a.UserID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disable the last admin: %v", err)
	}
	userB := name("admin")
	if _, err := s.Register(t.Context(), invite(t, s, RoleAdmin), userB, password); err != nil {
		t.Fatal(err)
	}
	if err := s.DisableUser(t.Context(), a.UserID, a.UserID); err != nil {
		t.Fatalf("disable one of two admins: %v", err)
	}
}

func TestAuditIsAppendOnly(t *testing.T) {
	_, pool := testService(t)
	var role string
	if err := pool.QueryRow(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != "arb_app" {
		t.Skipf("connected as %s, not the application role", role)
	}
	for _, stmt := range []string{`UPDATE arb.access_audit SET action = 'x'`, `DELETE FROM arb.access_audit`} {
		_, err := pool.Exec(t.Context(), stmt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s: %v, want insufficient privilege", stmt, err)
		}
	}
}

// TestHousekeepFailuresAreIndependent blocks the session purge until it
// times out: the invitations are purged all the same.
func TestHousekeepFailuresAreIndependent(t *testing.T) {
	s, pool := testService(t)
	_, a := member(t, s)
	inv, err := s.CreateInvitation(t.Context(), pgtype.UUID{}, RoleMember, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE arb.invitations SET created_at = now() - interval '9 days', expires_at = now() - interval '8 days'
		WHERE invitation_id = $1`, inv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE arb.sessions SET expires_at = now() - interval '8 days' WHERE user_id = $1`, a.UserID); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM arb.sessions WHERE user_id = $1 FOR UPDATE`, a.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.Housekeep(t.Context()); err == nil {
		t.Fatal("the blocked session purge reported no error")
	}
	var left int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM arb.invitations WHERE invitation_id = $1`, inv.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the failed session purge stopped the invitation purge: %d left, %v", left, err)
	}
}

// TestKeyIssuanceRacesGrantRemoval checks that a key request waiting behind
// a concurrent removal of the api grant sees the removal: it must not issue
// a key that the removal's revocation missed and a later grant would revive.
func TestKeyIssuanceRacesGrantRemoval(t *testing.T) {
	s, pool := testService(t)
	_, a := member(t, s, GrantAPI)

	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM arb.users WHERE user_id = $1 FOR UPDATE`, a.UserID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.CreateKey(t.Context(), a, "late", []string{ScopeRead}) // a's Principal still holds api
		done <- err
	}()
	time.Sleep(200 * time.Millisecond) // CreateKey now waits for the user lock
	if _, err := tx.Exec(t.Context(), `DELETE FROM arb.grants WHERE user_id = $1 AND scope = 'api'`, a.UserID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrForbidden) {
		t.Fatalf("key issued after the grant was removed: %v", err)
	}
}
