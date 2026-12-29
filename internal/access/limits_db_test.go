package access

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// limitsFixture is a handler whose users have three requests an hour.
type limitsFixture struct {
	service *Service
	config  HTTPConfig
	handler http.Handler
}

func newLimitsFixture(t *testing.T, routes ...Route) *limitsFixture {
	t.Helper()
	s, _ := testService(t)
	f := &limitsFixture{service: s, config: HTTPConfig{
		Service: s, InsecureCookies: true, RequestLimit: NewLimiter(time.Hour, 3), Refused: NewRefused(),
		KeyLimit:    NewLimiter(time.Microsecond, 1000),
		Streams:     newStreams(nil, StreamsConfig{MaxPerUser: 2, MaxTotal: 3}),
		ResolveView: func(preset, size string) (string, string, error) { return preset, size, nil },
	}}
	f.handler = Handler(f.config, routes...)
	return f
}

// session logs user in and returns the cookie's value.
func (f *limitsFixture) session(t *testing.T, user string) string {
	t.Helper()
	sess, err := f.service.Login(t.Context(), user, password)
	if err != nil {
		t.Fatal(err)
	}
	return sess.Token
}

// do sends a request with a session or, for a token with the key prefix, a key.
func (f *limitsFixture) do(ctx context.Context, method, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, method, path, nil)
	if strings.HasPrefix(token, KeyPrefix) {
		r.Header.Set("Authorization", "Bearer "+token)
	} else if token != "" {
		r.AddCookie(&http.Cookie{Name: InsecureCookie, Value: token})
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func (f *limitsFixture) expect(t *testing.T, method, path, token string, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := f.do(t.Context(), method, path, token)
	if w.Code != want {
		t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
	}
	return w
}

// exhaust uses up the requests of token's user.
func (f *limitsFixture) exhaust(t *testing.T, token string) {
	t.Helper()
	for range 3 {
		f.expect(t, "GET", "/v1/settings", token, http.StatusOK)
	}
	w := f.expect(t, "GET", "/v1/settings", token, http.StatusTooManyRequests)
	if w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "request limit reached") {
		t.Fatalf("Retry-After %q, body %s", w.Header().Get("Retry-After"), w.Body)
	}
}

func TestRequestLimitPerUserAndCredentialKind(t *testing.T) {
	f := newLimitsFixture(t, Route{Pattern: "GET /v1/open", Auth: AuthPublic,
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})})
	user, p := member(t, f.service, GrantAPI)
	first, second := f.session(t, user), f.session(t, user)
	key, err := f.service.CreateKey(t.Context(), p, "qa", []string{ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := member(t, f.service)

	f.exhaust(t, key.Secret)
	f.exhaust(t, first) // the key did not use the session's requests
	f.expect(t, "GET", "/v1/settings", second, http.StatusTooManyRequests)
	f.expect(t, "GET", "/v1/settings", f.session(t, other), http.StatusOK)
	f.expect(t, "GET", "/v1/open", first, http.StatusOK)
	if n := testutil.ToFloat64(f.config.Refused.WithLabelValues(refusedRequests)); n != 3 {
		t.Errorf("%v refused requests counted, want 3", n)
	}
}

// TestAccessCanBeTakenAwayWithoutRequestsLeft: whoever uses up a user's
// requests must not keep the access that the user wants to end.
func TestAccessCanBeTakenAwayWithoutRequestsLeft(t *testing.T) {
	noContent := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	f := newLimitsFixture(t,
		Route{Pattern: "DELETE /v1/exempt", Auth: AuthSession, Handler: noContent, Exempt: true},
		Route{Pattern: "DELETE /v1/counted", Auth: AuthSession, Handler: noContent})
	user, p := member(t, f.service, GrantAPI)
	adminName := name("a")
	if _, err := f.service.Register(t.Context(), invite(t, f.service, RoleAdmin), adminName, password); err != nil {
		t.Fatal(err)
	}
	adminUser := login(t, f.service, adminName)
	inv, err := f.service.CreateInvitation(t.Context(), adminUser.UserID, RoleMember, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var keys [2]Key
	for i := range keys {
		if keys[i], err = f.service.CreateKey(t.Context(), p, "qa", []string{ScopeRead}); err != nil {
			t.Fatal(err)
		}
	}

	session, admin := f.session(t, user), f.session(t, adminName)
	f.exhaust(t, session)
	f.exhaust(t, admin)

	f.expect(t, "POST", "/v1/keys", session, http.StatusTooManyRequests)
	f.expect(t, "DELETE", "/v1/counted", session, http.StatusTooManyRequests)
	f.expect(t, "DELETE", "/v1/exempt", session, http.StatusNoContent)
	f.expect(t, "GET", "/v1/me", session, http.StatusOK)
	f.expect(t, "GET", "/v1/keys", session, http.StatusOK)
	f.expect(t, "DELETE", "/v1/keys/"+keys[0].ID.String(), session, http.StatusNoContent)
	f.expect(t, "POST", "/v1/auth/logout", session, http.StatusNoContent)
	f.expect(t, "GET", "/v1/me", session, http.StatusUnauthorized)

	at := "/v1/admin/users/" + p.UserID.String()
	f.expect(t, "PUT", at+"/grants/bot", admin, http.StatusTooManyRequests)
	f.expect(t, "GET", "/v1/admin/users", admin, http.StatusOK)
	f.expect(t, "GET", "/v1/admin/invitations", admin, http.StatusOK)
	f.expect(t, "DELETE", "/v1/admin/invitations/"+inv.ID.String(), admin, http.StatusNoContent)
	f.expect(t, "DELETE", "/v1/admin/keys/"+keys[1].ID.String(), admin, http.StatusNoContent)
	f.expect(t, "DELETE", at+"/grants/api", admin, http.StatusNoContent)
	f.expect(t, "POST", at+"/disable", admin, http.StatusNoContent)
}

// listQueries counts the two list queries of the admin pages. The generated
// SQL starts with the name of its query.
type listQueries struct{ n atomic.Int32 }

func (l *listQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "name: ListUsers ") || strings.Contains(q.SQL, "name: ListInvitations ") {
		l.n.Add(1)
	}
	return ctx
}

func (*listQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestUnlimitedAdminListsAreOnlyForAdmins: the lists are exempt and have no
// LIMIT, so nobody else may start their queries.
func TestUnlimitedAdminListsAreOnlyForAdmins(t *testing.T) {
	s, pool := testService(t)
	config := pool.Config()
	lists := &listQueries{}
	config.ConnConfig.Tracer = lists
	traced, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	f := newLimitsFixture(t)
	f.config.Service = NewService(traced, Config{Argon2: cheap})
	f.handler = Handler(f.config)

	user, _ := member(t, s)
	adminName := name("a")
	if _, err := s.Register(t.Context(), invite(t, s, RoleAdmin), adminName, password); err != nil {
		t.Fatal(err)
	}
	session, admin := f.session(t, user), f.session(t, adminName)
	paths := []string{"/v1/admin/users", "/v1/admin/invitations"}
	for _, path := range paths {
		f.expect(t, "GET", path, session, http.StatusForbidden)
		f.expect(t, "GET", path, "", http.StatusUnauthorized)
	}
	if n := lists.n.Load(); n != 0 {
		t.Errorf("%d list queries ran for a member", n)
	}
	for _, path := range paths {
		f.expect(t, "GET", path, admin, http.StatusOK)
	}
	if n := lists.n.Load(); n != 2 {
		t.Errorf("%d list queries seen for an admin, want 2", n)
	}
}

func TestStreamLimitsAnswer(t *testing.T) {
	opened := make(chan struct{})
	f := newLimitsFixture(t, Route{Pattern: "GET /v1/stream", Auth: AuthStream,
		Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			opened <- struct{}{}
			<-r.Context().Done()
		})})
	user := func() string {
		username, _ := member(t, f.service, GrantAPI)
		return f.session(t, username)
	}
	a, b := user(), user()
	open := func(token string) (end func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.do(ctx, "GET", "/v1/stream", token)
		}()
		select {
		case <-opened:
		case <-time.After(10 * time.Second):
			t.Fatal("the stream did not open")
		}
		return func() { cancel(); <-done }
	}
	refused := func(token string, status int, reason string) {
		t.Helper()
		w := f.expect(t, "GET", "/v1/stream", token, status)
		if w.Header().Get("Retry-After") != "5" {
			t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
		}
		if n := testutil.ToFloat64(f.config.Refused.WithLabelValues(reason)); n != 1 {
			t.Errorf("%v refusals %s counted, want 1", n, reason)
		}
	}
	endA := open(a)
	defer open(a)()
	refused(a, http.StatusTooManyRequests, refusedAccountStreams)
	defer open(b)()
	refused(b, http.StatusServiceUnavailable, refusedAllStreams)
	endA()
	defer open(b)()
}
