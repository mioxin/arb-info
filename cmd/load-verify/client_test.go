package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/topology"
)

// fakeAPI is the login, the stream and the snapshot of the API. Every
// connection of a stream plays the next script; the last one is repeated.
type fakeAPI struct {
	*httptest.Server
	scripts []func(*fakeConn)

	mu     sync.Mutex
	logins []login
	valid  map[string]bool // the sessions that are accepted
	opened int
	// refuse is how many streams are turned away after the first one.
	refuse int
}

type login struct {
	name string
	at   time.Time
}

type fakeConn struct {
	*websocket.Conn
	t      *testing.T
	ctx    context.Context
	api    *fakeAPI
	cursor int64
}

func newFakeAPI(t *testing.T, scripts ...func(*fakeConn)) *fakeAPI {
	f := &fakeAPI{scripts: scripts, valid: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var user struct{ Username string }
		if err := json.NewDecoder(r.Body).Decode(&user); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.logins = append(f.logins, login{user.Username, time.Now()})
		token := fmt.Sprintf("session-%d", len(f.logins))
		f.valid[token] = true
		http.SetCookie(w, &http.Cookie{Name: access.SecureCookie, Value: token, Path: "/", Secure: true})
	})
	allowed := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		c, err := r.Cookie(access.SecureCookie)
		if err != nil || !f.valid[c.Value] {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /v1/stream", func(w http.ResponseWriter, r *http.Request) {
		if !allowed(w, r) {
			return
		}
		f.mu.Lock()
		refused := f.opened > 0 && f.refuse > 0
		if refused {
			f.refuse--
		}
		f.mu.Unlock()
		if refused {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		f.mu.Lock()
		script := f.scripts[min(f.opened, len(f.scripts)-1)]
		f.opened++
		f.mu.Unlock()
		script(&fakeConn{Conn: conn, t: t, ctx: conn.CloseRead(r.Context()), api: f, cursor: 100})
	})
	mux.HandleFunc("GET /v1/signals", func(w http.ResponseWriter, r *http.Request) {
		if allowed(w, r) {
			now := time.Now()
			_ = json.NewEncoder(w).Encode(frame{Type: "stream.snapshot.v1", Signals: []upsert{
				testSignal("rest", 1, now.Add(-300*time.Millisecond)),
				expiredSignal("rest-old", now),
			}})
		}
	})
	f.Server = httptest.NewTLSServer(mux)
	t.Cleanup(f.Close)
	return f
}

// revoke makes the server refuse the sessions so far.
func (f *fakeAPI) revoke() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.valid)
}

// testSignal is a revision whose two books are new and left the exchange at
// source; the buying side is older.
func testSignal(episode string, revision int64, source time.Time) upsert {
	return upsert{
		EpisodeID: episode, Revision: revision, PresetVersion: "p", RequestedQuote: "100",
		FirstSeenMS: source.UnixMilli(), CalculatedAtMS: source.Add(10 * time.Millisecond).UnixMilli(),
		ExpiresAtMS: time.Now().Add(time.Minute).UnixMilli(),
		Buy:         leg{"a", "e", 10 * revision, source.Add(-100 * time.Millisecond).UnixMilli()},
		Sell:        leg{"b", "e", 10 * revision, source.UnixMilli()},
	}
}

func expiredSignal(episode string, now time.Time) upsert {
	s := testSignal(episode, 1, now.Add(-3*time.Second))
	s.ExpiresAtMS = now.Add(-time.Second).UnixMilli()
	return s
}

func (c *fakeConn) send(f frame) {
	f.Epoch, f.Cursor = "epoch", c.cursor
	raw, err := json.Marshal(f)
	if err != nil {
		c.t.Error(err)
	}
	_ = c.Write(c.ctx, websocket.MessageText, raw) // the client may have left
}

func (c *fakeConn) snapshot(signals ...upsert) {
	c.send(frame{Type: "stream.snapshot.v1", Signals: signals})
}

func (c *fakeConn) change(s upsert) {
	c.cursor++
	c.send(frame{Type: "stream.change.v1", Change: mutation{Type: "signal.upsert.v1", Signal: &s}})
}

func (c *fakeConn) hold() { <-c.ctx.Done() }

// play runs one stream against the scripts until done says so.
func play(t *testing.T, relogin time.Duration, done func(*fakeAPI) bool, scripts ...func(*fakeConn)) (*client, *fakeAPI) {
	t.Helper()
	api := newFakeAPI(t, scripts...)
	p := loadProfile(t)
	p.Clients.WebSocket, p.Clients.PerAccount, p.Clients.Slow = 1, 1, 0
	p.Clients.RestEvery = 20 * time.Millisecond
	c := newClient(api.URL, p, []*account{{name: "load-1", password: "secret"}}, []topology.View{{PresetVersion: "p", RequestedQuote: "100"}}, relogin)
	c.measuring.Store(true)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ended := make(chan struct{})
	go func() { defer close(ended); c.run(ctx) }()
	for deadline := time.Now().Add(20 * time.Second); !done(api); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the scripts did not finish")
			break
		}
	}
	stop()
	<-ended
	return c, api
}

// after waits until a script closes finished; the client then gets a moment
// to read what was sent last.
func after(finished chan struct{}) func(*fakeAPI) bool {
	return func(*fakeAPI) bool {
		select {
		case <-finished:
			time.Sleep(100 * time.Millisecond)
			return true
		default:
			return false
		}
	}
}

func reasons(s *stream) (out []string) {
	for _, h := range s.holes {
		out = append(out, h.reason)
	}
	return out
}

func TestStreamEvents(t *testing.T) {
	finished := make(chan struct{})
	c, _ := play(t, time.Hour, after(finished), func(conn *fakeConn) {
		now := time.Now()
		conn.snapshot(testSignal("known", 5, now.Add(-time.Second)), expiredSignal("old", now))
		// Late: 1.2 s after its source.
		conn.change(testSignal("late", 1, now.Add(-1200*time.Millisecond)))
		// A refresh repeats both books.
		refresh := testSignal("known", 5, now.Add(-time.Second))
		refresh.Revision = 6
		conn.change(refresh)
		// One new book counts from that book.
		half := refresh
		half.Revision, half.Buy = 7, leg{"a", "e", 999, now.Add(-200 * time.Millisecond).UnixMilli()}
		conn.change(half)
		// Two revisions are missing.
		conn.change(testSignal("known", 10, now.Add(-50*time.Millisecond)))
		// The clock of the exchange is ahead.
		conn.change(testSignal("future", 1, now.Add(time.Minute)))
		close(finished)
		conn.hold()
	})
	want := events{Snapshots: 1, Upserts: 5, Timed: 3, TimedCurrent: 3, Refreshes: 1, Skipped: 2, Invalid: 1, FutureSource: 1, ExpiredShown: 1}
	if got := c.streams[0].follower.events; got != want {
		t.Errorf("events\n%+v, want\n%+v", got, want)
	}
	total := c.streams[0].follower.latencies.Total
	if total.n != 3 || total.within(800) != 2.0/3 || total.max < 1200*time.Millisecond || total.max > 3*time.Second {
		t.Errorf("%d samples, %v within 800 ms, max %v: want the late one alone above", total.n, total.within(800), total.max)
	}
	if c.rest.Answers == 0 || c.rest.ExpiredShown != c.rest.Answers || int64(len(c.rest.polls)) != c.rest.Answers || c.rest.polls[0].current != 1 {
		t.Errorf("REST %+v, want an expired signal and a current one in every answer", c.rest)
	}
	if age := c.rest.Age; age.max < 300*time.Millisecond || age.within(200) != 0 {
		t.Errorf("REST age up to %v, want at least 300 ms", age.max)
	}
}

func TestSkippedCursorStartsAgain(t *testing.T) {
	finished := make(chan struct{})
	c, api := play(t, time.Hour, after(finished), func(conn *fakeConn) {
		conn.snapshot()
		conn.cursor++ // one frame is lost
		conn.change(testSignal("a", 1, time.Now()))
		conn.hold()
	}, func(conn *fakeConn) {
		conn.snapshot()
		conn.change(testSignal("b", 1, time.Now().Add(-10*time.Millisecond)))
		close(finished)
		conn.hold()
	})
	s := c.streams[0]
	if ev := s.follower.events; ev.CursorBreaks != 1 || ev.Snapshots != 2 || ev.Timed != 1 {
		t.Errorf("events %+v, want one break and a new snapshot", ev)
	}
	if got := reasons(s); len(got) != 2 || got[1] != holeCursor || len(api.logins) != 1 {
		t.Errorf("holes %v after %d logins, want the cursor break in the same session", got, len(api.logins))
	}
}

func TestExpiredSessionLogsInAgain(t *testing.T) {
	finished := make(chan struct{})
	c, api := play(t, time.Hour, after(finished), func(conn *fakeConn) {
		conn.snapshot()
		// The client answers when it reads on, so it has the snapshot. Before
		// that a REST answer could end the session while it still connects.
		if err := conn.Ping(conn.ctx); err != nil {
			t.Error(err)
		}
		conn.api.revoke()
		_ = conn.Close(access.CloseRevoked, "session ended")
	}, func(conn *fakeConn) {
		conn.snapshot()
		close(finished)
		conn.hold()
	})
	if got := reasons(c.streams[0]); len(got) != 2 || got[1] != holeSession || len(api.logins) < 2 {
		t.Errorf("holes %v after %d logins, want one ended session and a new login", got, len(api.logins))
	}
}

func TestPlannedLogin(t *testing.T) {
	c, _ := play(t, 200*time.Millisecond, func(f *fakeAPI) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.opened >= 3
	}, func(conn *fakeConn) {
		conn.snapshot()
		conn.hold()
	})
	got := reasons(c.streams[0])
	if len(got) < 2 || got[0] != holeStart || got[1] != holeRelogin {
		t.Errorf("holes %v, want planned logins after the start", got)
	}
	if ev := c.streams[0].follower.events; ev.CursorBreaks != 0 || ev.Invalid != 0 {
		t.Errorf("events %+v: a planned login is no fault", ev)
	}
}

func TestLoginsAreSpread(t *testing.T) {
	fakeNode(t, `echo "{\"event\":\"live\",\"at_ms\":$(date +%s%3N)}"
cat > /dev/null
`)
	api := newFakeAPI(t, func(conn *fakeConn) {
		conn.snapshot()
		conn.hold()
	})
	p := loadProfile(t)
	p.Clients.WebSocket, p.Clients.PerAccount, p.Clients.Slow = 6, 2, 0
	accounts := []*account{{name: "a"}, {name: "b"}, {name: "c"}}
	c := newClient(api.URL, p, accounts, []topology.View{{PresetVersion: "p", RequestedQuote: "100"}}, 2*time.Second)
	page := &browser{
		client: c, account: &account{name: "page"},
		renders: newRenders(newBus(topology.View{}), 400, 800),
	}
	ctx, stop := context.WithTimeout(t.Context(), 3900*time.Millisecond) // two logins of each account
	defer stop()
	var clients sync.WaitGroup
	clients.Go(func() { c.run(ctx) })
	clients.Go(func() { page.run(ctx) })
	clients.Wait()

	var names []string
	for i, l := range api.logins {
		names = append(names, l.name)
		if i > 0 && l.at.Sub(api.logins[i-1].at) < loginEvery/2 {
			t.Errorf("login %d of %s came %v after the one before", i+1, l.name, l.at.Sub(api.logins[i-1].at))
		}
	}
	if want := []string{"a", "b", "c", "page", "a", "b", "c", "page"}; !slices.Equal(names, want) {
		t.Errorf("logins of %v, want %v", names, want)
	}
	for i, s := range c.streams {
		if got := reasons(s); !slices.Equal(got, []string{holeStart, holeRelogin}) {
			t.Errorf("stream %d: holes %v, want the start and one planned login", i, got)
		} else if h := s.holes[1]; h.to.Sub(h.from) > loginEvery {
			t.Errorf("stream %d: the planned login took %v, with the wait for the other accounts", i, h.to.Sub(h.from))
		}
	}
}

func TestOutageAfterPlannedLogin(t *testing.T) {
	c, _ := play(t, time.Second, func(f *fakeAPI) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.opened >= 2
	}, func(conn *fakeConn) {
		conn.api.mu.Lock()
		conn.api.refuse = 3
		conn.api.mu.Unlock()
		conn.snapshot()
		conn.hold()
	}, func(conn *fakeConn) {
		conn.snapshot()
		conn.hold()
	})
	s := c.streams[0]
	if got := reasons(s); len(got) < 3 || got[1] != holeRelogin || got[2] != holeLost {
		t.Fatalf("holes %v, want the outage after the planned login on its own", got)
	}
	if lost := s.holes[2]; lost.to.Sub(lost.from) < 2*retryAfter {
		t.Errorf("the outage lasted %v, want the time of three refusals", lost.to.Sub(lost.from))
	}
}

func TestLoginTime(t *testing.T) {
	from := time.Unix(1_800_000_000, 0)
	at := func(seconds int) time.Time { return from.Add(time.Duration(seconds) * time.Second) }
	holes := []hole{
		{at(-1), at(2), holeRelogin},
		{at(10), at(20), holeLost},
		{at(100), at(400), holeRelogin}, // hung
	}
	if got, want := loginTime(holes, from, at(600)), 2*time.Second+loginWithin; got != want {
		t.Errorf("excused %v, want %v", got, want)
	}
}

func TestCurrentShare(t *testing.T) {
	from := time.Unix(1_800_000_000, 0)
	at := func(second int) time.Time { return from.Add(time.Duration(second) * time.Second) }
	// Ten seconds, one answer each; -1 is a request that failed.
	answers := func(current ...int) (out []poll) {
		for i, n := range current {
			if n >= 0 {
				out = append(out, poll{at(i), n})
			}
		}
		return out
	}
	for name, tc := range map[string]struct {
		polls   []poll
		excused []interval
		want    float64
	}{
		"complete":             {answers(4, 4, 4, 4, 4, 4, 4, 4, 4, 4), nil, 1},
		"one signal of four":   {answers(1, 1, 1, 1, 1, 1, 1, 1, 1, 1), nil, 0.25},
		"more is not better":   {answers(8, 0, 8, 0, 8, 0, 8, 0, 8, 0), nil, 0.5},
		"failed and not made":  {answers(4, 4, 4, 4, 4, -1, -1, -1), nil, 0.5},
		"empty in the excuse":  {answers(4, 4, 0, 0, 0, 0, 4, 4, 4, 4), []interval{{at(2), at(6)}}, 1},
		"empty after a burst":  {answers(4, 4, 4, 0, 0, 0, 0, 0, 0, 0), []interval{{at(0), at(3)}}, 0},
		"nothing ever arrived": {nil, nil, 0},
	} {
		if got := currentShare(tc.polls, from, at(10), time.Second, 4, tc.excused); got == nil || *got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if got := currentShare(nil, from, at(10), time.Second, 4, []interval{{from, at(10)}}); got != nil {
		t.Errorf("without a time that counts: %v, want none", *got)
	}
}
