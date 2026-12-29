package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	cookieName = "arb_session" // API_INSECURE_COOKIES=1
	// authPerMinute is the replicas' login and registration limit per
	// client address (API_RATE_AUTH_PER_MINUTE).
	authPerMinute = 30
	// revocationBound is the contract's limit for closing an open stream
	// after its access ends.
	revocationBound = 5 * time.Second
)

// --- HTTP client

type call struct {
	method, path string
	body         any
	cookie, key  string
	ip           string
	header       http.Header
}

type reply struct {
	status int
	body   []byte
	cookie string // session cookie set by the response
	header http.Header
}

func (h *harness) do(ctx context.Context, replica int, c call) (reply, error) {
	var body io.Reader
	if c.body != nil {
		b, err := json.Marshal(c.body)
		if err != nil {
			return reply{}, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, c.method, h.api[replica].base+c.path, body)
	if err != nil {
		return reply{}, err
	}
	if c.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range c.header {
		req.Header[k] = vs
	}
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: c.cookie})
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	ip := c.ip
	if ip == "" {
		ip = h.clientIP()
	}
	req.Header.Set("X-Forwarded-For", ip)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	r := reply{status: resp.StatusCode, body: b, header: resp.Header}
	for _, ck := range resp.Cookies() {
		if ck.Name == cookieName {
			r.cookie = ck.Value
		}
	}
	return r, err
}

// expect performs a call and checks its status.
func (h *harness) expect(ctx context.Context, replica int, c call, want int) (reply, error) {
	r, err := h.do(ctx, replica, c)
	if err != nil {
		return r, fmt.Errorf("%s %s: %w", c.method, c.path, err)
	}
	if r.status != want {
		return r, fmt.Errorf("%s %s on replica %d: status %d, want %d (%s)", c.method, c.path, replica+1, r.status, want, strings.TrimSpace(string(r.body)))
	}
	return r, nil
}

// --- accounts

type user struct {
	name, password, id, cookie string
}

func (h *harness) bootstrap(ctx context.Context) error {
	invite := exec.CommandContext(ctx, h.env.accessctlBin, "invite", "-role", "admin", "-grants", "api,bot,channel", "-ttl", "1h")
	invite.Env = append(os.Environ(), "POSTGRES_DSN="+h.env.apiDSN)
	out, err := invite.Output()
	if err != nil {
		return fmt.Errorf("accessctl invite: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	inv := h.secret(lines[len(lines)-1])
	admin, err := h.register(ctx, 0, inv, "admin")
	if err != nil {
		return err
	}
	h.adminCookie = admin.cookie
	return nil
}

// register creates an account with the invitation and logs it in.
func (h *harness) register(ctx context.Context, replica int, invitation, prefix string) (user, error) {
	u := user{name: prefix + "-" + strings.ToLower(rand.Text()[:8]), password: h.secret(rand.Text())}
	if _, err := h.expect(ctx, replica, call{method: "POST", path: "/v1/auth/register",
		body: map[string]string{"invitation": invitation, "username": u.name, "password": u.password}}, http.StatusCreated); err != nil {
		return u, err
	}
	return u, h.login(ctx, replica, &u)
}

func (h *harness) login(ctx context.Context, replica int, u *user) error {
	r, err := h.expect(ctx, replica, call{method: "POST", path: "/v1/auth/login",
		body: map[string]string{"username": u.name, "password": u.password}}, http.StatusOK)
	if err != nil {
		return err
	}
	u.cookie = h.secret(r.cookie)
	me, err := h.expect(ctx, replica, call{method: "GET", path: "/v1/me", cookie: u.cookie}, http.StatusOK)
	if err != nil {
		return err
	}
	var m struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(me.body, &m); err != nil {
		return err
	}
	u.id = m.UserID
	return nil
}

func (h *harness) invitation(ctx context.Context, role string, grants []string, ttl int) (id, token string, err error) {
	r, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/admin/invitations", cookie: h.adminCookie,
		body: map[string]any{"role": role, "grants": grants, "ttl_seconds": ttl}}, http.StatusCreated)
	if err != nil {
		return "", "", err
	}
	var inv struct {
		ID    string `json:"invitation_id"`
		Token string `json:"invitation"`
	}
	if err := json.Unmarshal(r.body, &inv); err != nil {
		return "", "", err
	}
	return inv.ID, h.secret(inv.Token), nil
}

func (h *harness) member(ctx context.Context, grants ...string) (user, error) {
	_, tok, err := h.invitation(ctx, "member", grants, 600)
	if err != nil {
		return user{}, err
	}
	return h.register(ctx, 0, tok, "member")
}

type key struct{ id, secret string }

func (h *harness) newKey(ctx context.Context, u user, scopes ...string) (key, error) {
	r, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/keys", cookie: u.cookie,
		body: map[string]any{"name": "qa", "scopes": scopes}}, http.StatusCreated)
	if err != nil {
		return key{}, err
	}
	var k struct {
		ID     string `json:"key_id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(r.body, &k); err != nil {
		return key{}, err
	}
	return key{id: k.ID, secret: h.secret(k.Secret)}, nil
}

// --- streams

type stream struct {
	conn   *websocket.Conn
	closed chan int // close status once the stream ends
}

// open dials /v1/stream on a replica and waits for the first snapshot.
func (h *harness) open(ctx context.Context, replica int, cookie, key string) (*stream, error) {
	header := http.Header{}
	if key != "" {
		header.Set("Authorization", "Bearer "+key)
	}
	if cookie != "" {
		header.Set("Cookie", cookieName+"="+cookie)
	}
	url := "ws" + strings.TrimPrefix(h.api[replica].base, "http") + "/v1/stream"
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(1 << 22)
	if _, _, err := conn.Read(dctx); err != nil {
		return nil, fmt.Errorf("first frame: %w", err)
	}
	s := &stream{conn: conn, closed: make(chan int, 1)}
	go func() {
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				s.closed <- int(websocket.CloseStatus(err))
				return
			}
		}
	}()
	return s, nil
}

// expectClose waits for the stream to end within the revocation bound
// after since with the close status want.
func (s *stream) expectClose(since time.Time, want int) (string, error) {
	var code int
	select {
	case code = <-s.closed:
	case <-time.After(time.Until(since.Add(revocationBound + 2*time.Second))):
		s.conn.CloseNow()
		return "still open", errors.New("stream not closed")
	}
	took := time.Since(since)
	obs := fmt.Sprintf("closed with %d after %d ms", code, took.Milliseconds())
	switch {
	case code != want:
		return obs, fmt.Errorf("close status %d, want %d", code, want)
	case took > revocationBound:
		return obs, fmt.Errorf("closed after %v, over the %v bound", took, revocationBound)
	}
	return obs, nil
}

// --- scenarios

func (h *harness) scenarios(ctx context.Context) {
	h.scenario("1 competing registrations",
		"8 concurrent registrations with one invitation on two replicas: 1x201 and 7x409, no 429 or 503; consumed, expired and revoked invitations are refused with 409",
		func() (string, error) { return h.competingRegistrations(ctx) })
	h.scenario("2 token replay",
		"a logged-out session, a revoked key and a rotated-away key are refused with 401; the replacement key works",
		func() (string, error) { return h.tokenReplay(ctx) })
	h.scenario("3 cross-user isolation",
		"member B gets 404 on A's key, changes only its own settings, gets 403 on admin endpoints; a key cannot manage keys or reach admin; a read key cannot write settings",
		func() (string, error) { return h.crossUser(ctx) })
	h.scenario("4 session expiry",
		"a session whose expires_at passed is refused with 401 on both replicas",
		func() (string, error) { return h.expiry(ctx) })
	h.scenario("5a second-replica key revocation",
		"a key revoked on replica 1 fails the next request on replica 2 (401) and its open stream on replica 2 closes with 4401 within 5 s",
		func() (string, error) { return h.revokeKey(ctx) })
	h.scenario("5b grant removal",
		"removing the api grant revokes the owner's keys: the key stream on replica 2 closes with 4401 within 5 s, the key then gets 401, and granting api again does not revive it",
		func() (string, error) { return h.removeGrant(ctx) })
	h.scenario("5c disabled user",
		"disabling a user closes their session stream on replica 2 with 4401 within 5 s; the session then gets 401",
		func() (string, error) { return h.disableUser(ctx) })
	h.scenario("5d out-of-band revocation",
		"a key revoked by direct SQL (no API call) closes its stream on replica 2 with 4401 within 5 s",
		func() (string, error) { return h.sqlRevocation(ctx) })
	h.scenario("6 rate limit and failed logins",
		"logins beyond the burst of 30 from one address get 429 with Retry-After; after 10 failed logins for one username the guessing client gets 429 while the owner logs in from another address",
		func() (string, error) { return h.throttle(ctx) })
	h.scenario("7 cross-origin requests",
		"a cross-site POST with a valid session cookie and a cross-origin WebSocket upgrade with a valid key are refused with 403",
		func() (string, error) { return h.crossOrigin(ctx) })
	h.scenario("7b read endpoints",
		"presets, markets and history need a session or a read key (401 without); a malformed history token or limit is 400; the clock is public; only an admin session lists invitations, and the list has no token material",
		func() (string, error) { return h.readEndpoints(ctx) })
	h.scenario("7c notify endpoints",
		"a binding link needs a web session and the bot grant and is limited to 5 per user; rules need a session or a settings key; another member's rule is 404 on both replicas; members get 403 on the notify admin endpoints; the admin sets and clears the channel",
		func() (string, error) { return h.notifyEndpoints(ctx) })
	h.scenario("7d requests per user",
		"a key gets 429 with Retry-After after a burst of 100 on replica 1, while the user's session, another user and replica 2 answer 200; with the session's requests used up too, the user still lists and revokes the key and logs out",
		func() (string, error) { return h.requestLimit(ctx) })
	h.scenario("7e streams of all users",
		"40 accounts open 200 streams on replica 1; the next one gets 503 with Retry-After and is counted, replica 2 accepts it, and a stream that ends frees its place",
		func() (string, error) { return h.streamCap(ctx) })
	h.scenario("8 fail closed without PostgreSQL",
		"with PostgreSQL frozen, REST answers 503 (not 401) and an open stream closes within 5 s; after recovery the key works again",
		func() (string, error) { return h.failClosed(ctx) })
}

func (h *harness) competingRegistrations(ctx context.Context) (string, error) {
	_, tok, err := h.invitation(ctx, "member", []string{"api"}, 600)
	if err != nil {
		return "", err
	}
	const n = 8
	statuses := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			r, err := h.do(ctx, i%2, call{method: "POST", path: "/v1/auth/register", body: map[string]string{
				"invitation": tok, "username": fmt.Sprintf("race-%d-%s", i, strings.ToLower(rand.Text()[:6])),
				"password": h.secret(rand.Text()),
			}})
			statuses[i], errs[i] = r.status, err
		})
	}
	close(start)
	wg.Wait()
	count := map[int]int{}
	for i, s := range statuses {
		if errs[i] != nil {
			return "", errs[i]
		}
		count[s]++
	}
	obs := fmt.Sprintf("statuses %v", count)
	if count[201] != 1 || count[409] != n-1 {
		return obs, errors.New("not exactly one registration succeeded")
	}
	reg := func(tok string) int {
		r, _ := h.do(ctx, 1, call{method: "POST", path: "/v1/auth/register",
			body: map[string]string{"invitation": tok, "username": "late-" + strings.ToLower(rand.Text()[:6]), "password": h.secret(rand.Text())}})
		return r.status
	}
	consumed := reg(tok)
	_, short, err := h.invitation(ctx, "member", nil, 1)
	if err != nil {
		return obs, err
	}
	revokedID, revoked, err := h.invitation(ctx, "member", nil, 600)
	if err != nil {
		return obs, err
	}
	if _, err := h.expect(ctx, 0, call{method: "DELETE", path: "/v1/admin/invitations/" + revokedID, cookie: h.adminCookie}, http.StatusNoContent); err != nil {
		return obs, err
	}
	time.Sleep(1500 * time.Millisecond)
	expired, withdrawn := reg(short), reg(revoked)
	obs += fmt.Sprintf("; consumed %d, expired %d, revoked %d", consumed, expired, withdrawn)
	if consumed != 409 || expired != 409 || withdrawn != 409 {
		return obs, errors.New("an unusable invitation was not refused with 409")
	}
	return obs, nil
}

func (h *harness) tokenReplay(ctx context.Context) (string, error) {
	m, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	second := m
	if err := h.login(ctx, 1, &second); err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 1, call{method: "POST", path: "/v1/auth/logout", cookie: second.cookie}, http.StatusNoContent); err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 0, call{method: "GET", path: "/v1/me", cookie: second.cookie}, http.StatusUnauthorized); err != nil {
		return "", fmt.Errorf("logged-out session: %w", err)
	}
	if _, err := h.expect(ctx, 0, call{method: "GET", path: "/v1/me", cookie: m.cookie}, http.StatusOK); err != nil {
		return "", fmt.Errorf("the other session: %w", err)
	}
	k1, err := h.newKey(ctx, m, "read")
	if err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: k1.secret}, http.StatusOK); err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 0, call{method: "DELETE", path: "/v1/keys/" + k1.id, cookie: m.cookie}, http.StatusNoContent); err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: k1.secret}, http.StatusUnauthorized); err != nil {
		return "", fmt.Errorf("revoked key: %w", err)
	}
	k2, err := h.newKey(ctx, m, "read")
	if err != nil {
		return "", err
	}
	r, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/keys/" + k2.id + "/rotate", cookie: m.cookie}, http.StatusCreated)
	if err != nil {
		return "", err
	}
	var fresh struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(r.body, &fresh); err != nil {
		return "", err
	}
	h.secret(fresh.Secret)
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: k2.secret}, http.StatusUnauthorized); err != nil {
		return "", fmt.Errorf("rotated-away key: %w", err)
	}
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: fresh.Secret}, http.StatusOK); err != nil {
		return "", fmt.Errorf("replacement key: %w", err)
	}
	return "logout 401, revoked key 401, rotated-away key 401, replacement 200", nil
}

func (h *harness) crossUser(ctx context.Context) (string, error) {
	a, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	b, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	ka, err := h.newKey(ctx, a, "read")
	if err != nil {
		return "", err
	}
	checks := []struct {
		replica int
		c       call
		want    int
	}{
		{1, call{method: "DELETE", path: "/v1/keys/" + ka.id, cookie: b.cookie}, 404},
		{1, call{method: "POST", path: "/v1/keys/" + ka.id + "/rotate", cookie: b.cookie}, 404},
		{0, call{method: "GET", path: "/v1/signals", key: ka.secret}, 200},
		{0, call{method: "PUT", path: "/v1/settings", cookie: b.cookie,
			body: map[string]string{"preset_version": "demo-preset-2", "requested_quote": "500"}}, 200},
		{1, call{method: "GET", path: "/v1/admin/users", cookie: b.cookie}, 403},
		{1, call{method: "PUT", path: "/v1/admin/users/" + b.id + "/grants/channel", cookie: b.cookie}, 403},
		{1, call{method: "POST", path: "/v1/admin/invitations", cookie: b.cookie,
			body: map[string]any{"role": "admin", "grants": []string{"api"}, "ttl_seconds": 60}}, 403},
		{0, call{method: "GET", path: "/v1/keys", key: ka.secret}, 403},
		{0, call{method: "POST", path: "/v1/keys", key: ka.secret, body: map[string]any{"name": "x"}}, 403},
		{0, call{method: "GET", path: "/v1/admin/users", key: ka.secret}, 403},
		{0, call{method: "PUT", path: "/v1/settings", key: ka.secret,
			body: map[string]string{"preset_version": "demo-preset-2", "requested_quote": "500"}}, 403},
	}
	for _, c := range checks {
		if _, err := h.expect(ctx, c.replica, c.c, c.want); err != nil {
			return "", err
		}
	}
	r, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/settings", cookie: a.cookie}, http.StatusOK)
	if err != nil {
		return "", err
	}
	var s struct {
		Preset string `json:"preset_version"`
	}
	if err := json.Unmarshal(r.body, &s); err != nil || s.Preset != "demo-preset-1" {
		return "", fmt.Errorf("A's settings changed: %s", r.body)
	}
	return fmt.Sprintf("%d isolation checks; A's settings stay %s", len(checks), s.Preset), nil
}

func (h *harness) readEndpoints(ctx context.Context) (string, error) {
	m, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	k, err := h.newKey(ctx, m, "read")
	if err != nil {
		return "", err
	}
	checks := []struct {
		replica int
		c       call
		want    int
	}{
		{0, call{method: "GET", path: "/v1/presets"}, 401},
		{0, call{method: "GET", path: "/v1/markets"}, 401},
		{0, call{method: "GET", path: "/v1/history"}, 401},
		{1, call{method: "GET", path: "/v1/markets", key: k.secret}, 200},
		{1, call{method: "GET", path: "/v1/history?limit=101", key: k.secret}, 400},
		{1, call{method: "GET", path: "/v1/history?after=AAAA", key: k.secret}, 400},
		{0, call{method: "GET", path: "/v1/clock"}, 200},
		{0, call{method: "GET", path: "/v1/admin/invitations", cookie: m.cookie}, 403},
		{0, call{method: "GET", path: "/v1/admin/invitations", key: k.secret}, 403},
	}
	for _, c := range checks {
		if _, err := h.expect(ctx, c.replica, c.c, c.want); err != nil {
			return "", err
		}
	}
	r, err := h.expect(ctx, 0, call{method: "GET", path: "/v1/presets", key: k.secret}, http.StatusOK)
	if err != nil {
		return "", err
	}
	var presets []struct {
		Version   string `json:"preset_version"`
		Quote     string `json:"quote_asset_id"`
		FeeSource string `json:"fee_source"`
		Reviewed  string `json:"reviewed_on"`
	}
	if err := json.Unmarshal(r.body, &presets); err != nil || len(presets) == 0 ||
		presets[0].Quote == "" || presets[0].FeeSource == "" || presets[0].Reviewed == "" {
		return "", fmt.Errorf("presets: %s", r.body)
	}
	r, err = h.expect(ctx, 1, call{method: "GET", path: "/v1/history?limit=2", cookie: m.cookie}, http.StatusOK)
	if err != nil {
		return "", err
	}
	var page struct {
		Changes []json.RawMessage `json:"changes"`
		Next    *string           `json:"next"`
	}
	if err := json.Unmarshal(r.body, &page); err != nil || page.Changes == nil {
		return "", fmt.Errorf("history page: %s", r.body)
	}
	r, err = h.expect(ctx, 0, call{method: "GET", path: "/v1/admin/invitations", cookie: h.adminCookie}, http.StatusOK)
	if err != nil {
		return "", err
	}
	if strings.Contains(string(r.body), "arbi_") || strings.Contains(string(r.body), "hash") {
		return "", errors.New("the invitation list carries token material")
	}
	var invs []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(r.body, &invs); err != nil || len(invs) == 0 {
		return "", fmt.Errorf("invitations: %s", r.body)
	}
	return fmt.Sprintf("%d checks; %d presets, a history page of %d, %d invitations listed without tokens",
		len(checks), len(presets), len(page.Changes), len(invs)), nil
}

func (h *harness) expiry(ctx context.Context) (string, error) {
	m, err := h.member(ctx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(m.cookie))
	tag, err := h.admin.Exec(ctx, `UPDATE arb.sessions SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, sum[:])
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", fmt.Errorf("%d sessions matched", tag.RowsAffected())
	}
	for replica := range h.api {
		if _, err := h.expect(ctx, replica, call{method: "GET", path: "/v1/me", cookie: m.cookie}, http.StatusUnauthorized); err != nil {
			return "", err
		}
	}
	return "expired session 401 on both replicas", nil
}

// streamingKey returns a member with the api grant, a read key and an open
// stream on replica 2.
func (h *harness) streamingKey(ctx context.Context) (user, key, *stream, error) {
	m, err := h.member(ctx, "api")
	if err != nil {
		return m, key{}, nil, err
	}
	k, err := h.newKey(ctx, m, "read")
	if err != nil {
		return m, k, nil, err
	}
	s, err := h.open(ctx, 1, "", k.secret)
	return m, k, s, err
}

func (h *harness) revokeKey(ctx context.Context) (string, error) {
	m, k, s, err := h.streamingKey(ctx)
	if err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 0, call{method: "DELETE", path: "/v1/keys/" + k.id, cookie: m.cookie}, http.StatusNoContent); err != nil {
		return "", err
	}
	committed := time.Now()
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: k.secret}, http.StatusUnauthorized); err != nil {
		return "", fmt.Errorf("next request on replica 2: %w", err)
	}
	obs, err := s.expectClose(committed, 4401)
	return "next REST request 401; stream " + obs, err
}

func (h *harness) removeGrant(ctx context.Context) (string, error) {
	m, k, s, err := h.streamingKey(ctx)
	if err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 0, call{method: "DELETE", path: "/v1/admin/users/" + m.id + "/grants/api", cookie: h.adminCookie}, http.StatusNoContent); err != nil {
		return "", err
	}
	committed := time.Now()
	obs, err := s.expectClose(committed, 4401)
	if err != nil {
		return obs, err
	}
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: k.secret}, http.StatusUnauthorized); err != nil {
		return obs, err
	}
	if _, err := h.expect(ctx, 0, call{method: "PUT", path: "/v1/admin/users/" + m.id + "/grants/api", cookie: h.adminCookie}, http.StatusNoContent); err != nil {
		return obs, err
	}
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/signals", key: k.secret}, http.StatusUnauthorized); err != nil {
		return obs, fmt.Errorf("key after re-grant: %w", err)
	}
	return "stream " + obs + "; key 401, still 401 after re-grant", nil
}

func (h *harness) disableUser(ctx context.Context) (string, error) {
	m, err := h.member(ctx)
	if err != nil {
		return "", err
	}
	s, err := h.open(ctx, 1, m.cookie, "")
	if err != nil {
		return "", err
	}
	if _, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/admin/users/" + m.id + "/disable", cookie: h.adminCookie}, http.StatusNoContent); err != nil {
		return "", err
	}
	committed := time.Now()
	obs, err := s.expectClose(committed, 4401)
	if err != nil {
		return obs, err
	}
	if _, err := h.expect(ctx, 1, call{method: "GET", path: "/v1/me", cookie: m.cookie}, http.StatusUnauthorized); err != nil {
		return obs, err
	}
	return "session stream " + obs + "; session 401", nil
}

func (h *harness) sqlRevocation(ctx context.Context) (string, error) {
	_, k, s, err := h.streamingKey(ctx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(k.secret))
	tag, err := h.admin.Exec(ctx, `UPDATE arb.api_keys SET revoked_at = now() WHERE secret_hash = $1`, sum[:])
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", fmt.Errorf("%d keys matched", tag.RowsAffected())
	}
	committed := time.Now()
	obs, err := s.expectClose(committed, 4401)
	return "stream " + obs, err
}

func (h *harness) throttle(ctx context.Context) (string, error) {
	r, err := h.member(ctx)
	if err != nil {
		return "", err
	}
	ip := h.clientIP()
	// Distinct unknown usernames, so only the per-address limit applies.
	probe := func() map[string]string {
		return map[string]string{"username": "nobody-" + strings.ToLower(rand.Text()[:8]), "password": "not the password at all"}
	}
	// The burst is the limit; slow Argon2 lets a token or two refill while
	// the burst is spent, so the first refusal may come a little later.
	first, retry := 0, ""
	for i := 1; i <= authPerMinute+10 && first == 0; i++ {
		resp, err := h.do(ctx, 0, call{method: "POST", path: "/v1/auth/login", ip: ip, body: probe()})
		if err != nil {
			return "", err
		}
		switch resp.status {
		case http.StatusUnauthorized:
		case http.StatusTooManyRequests:
			first, retry = i, resp.header.Get("Retry-After")
		default:
			return "", fmt.Errorf("login %d: status %d", i, resp.status)
		}
	}
	switch {
	case first == 0:
		return "", fmt.Errorf("no 429 within %d logins", authPerMinute+10)
	case first <= authPerMinute:
		return "", fmt.Errorf("429 at login %d, inside the burst of %d", first, authPerMinute)
	case retry == "":
		return "", errors.New("429 without Retry-After")
	}

	// Ten failures for one username from one client stop that client only.
	guesser := h.clientIP()
	bad := map[string]string{"username": r.name, "password": "not the password at all"}
	for i := range 10 {
		if _, err := h.expect(ctx, 1, call{method: "POST", path: "/v1/auth/login", ip: guesser, body: bad}, http.StatusUnauthorized); err != nil {
			return "", fmt.Errorf("failed login %d: %w", i+1, err)
		}
	}
	right := map[string]string{"username": r.name, "password": r.password}
	if _, err := h.expect(ctx, 1, call{method: "POST", path: "/v1/auth/login", ip: guesser, body: right}, http.StatusTooManyRequests); err != nil {
		return "", fmt.Errorf("guessing client after 10 failures: %w", err)
	}
	ok, err := h.expect(ctx, 1, call{method: "POST", path: "/v1/auth/login", body: right}, http.StatusOK)
	if err != nil {
		return "", fmt.Errorf("owner from another address: %w", err)
	}
	h.secret(ok.cookie)
	return fmt.Sprintf("burst %d: first 429 at login %d from one address (Retry-After %s s); after 10 failures the guessing client gets 429, the owner from another address 200", authPerMinute, first, retry), nil
}

func (h *harness) crossOrigin(ctx context.Context) (string, error) {
	m, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	cross := http.Header{"Sec-Fetch-Site": {"cross-site"}, "Origin": {"https://evil.example"}}
	if _, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/auth/logout", cookie: m.cookie, header: cross}, http.StatusForbidden); err != nil {
		return "", fmt.Errorf("cross-site logout: %w", err)
	}
	if _, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/auth/login", header: cross,
		body: map[string]string{"username": m.name, "password": m.password}}, http.StatusForbidden); err != nil {
		return "", fmt.Errorf("cross-site login: %w", err)
	}
	k, err := h.newKey(ctx, m, "read")
	if err != nil {
		return "", err
	}
	url := "ws" + strings.TrimPrefix(h.api[1].base, "http") + "/v1/stream"
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(dctx, url, &websocket.DialOptions{HTTPHeader: http.Header{
		"Authorization": {"Bearer " + k.secret}, "Origin": {"https://evil.example"},
	}})
	if err == nil {
		conn.CloseNow()
		return "", errors.New("cross-origin WebSocket upgrade accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		return "", fmt.Errorf("cross-origin upgrade: %v", err)
	}
	// The same-origin request still works, so the refusals came from the
	// origin check.
	if _, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/auth/logout", cookie: m.cookie}, http.StatusNoContent); err != nil {
		return "", err
	}
	return "cross-site logout 403, cross-site login 403, cross-origin upgrade 403, same-origin logout 204", nil
}

func (h *harness) failClosed(ctx context.Context) (string, error) {
	_, k, s, err := h.streamingKey(ctx)
	if err != nil {
		return "", err
	}
	compose := func(args ...string) error {
		out, err := exec.CommandContext(ctx, h.env.compose[0], append(h.env.compose[1:], args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("compose %v: %v: %s", args, err, out)
		}
		return nil
	}
	if err := compose("pause", "postgres"); err != nil {
		return "", err
	}
	paused := time.Now()
	unpaused := false
	defer func() {
		if !unpaused {
			_ = compose("unpause", "postgres")
		}
	}()
	r, err := h.do(ctx, 1, call{method: "GET", path: "/v1/signals", key: k.secret})
	if err != nil {
		return "", err
	}
	if r.status != http.StatusServiceUnavailable {
		return "", fmt.Errorf("REST without PostgreSQL: %d, want 503", r.status)
	}
	obs, err := s.expectClose(paused, 1011)
	obs = "REST 503; stream " + obs
	if err != nil {
		return obs, err
	}
	if err := compose("unpause", "postgres"); err != nil {
		return obs, err
	}
	unpaused = true
	deadline := time.Now().Add(15 * time.Second)
	for {
		r, err := h.do(ctx, 1, call{method: "GET", path: "/v1/signals", key: k.secret})
		if err == nil && r.status == http.StatusOK {
			return obs + "; REST 200 after recovery", nil
		}
		if time.Now().After(deadline) {
			return obs, fmt.Errorf("no recovery: %d %v", r.status, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
