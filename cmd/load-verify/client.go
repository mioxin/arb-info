package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/topology"
)

const (
	requestTimeout = 5 * time.Second
	dialTimeout    = 10 * time.Second
	retryAfter     = 500 * time.Millisecond
	// loginWithin is the longest a planned login takes: the request and the
	// connection after it.
	loginWithin = requestTimeout + dialTimeout
	// loginEvery keeps the logins of the accounts apart. The API hashes only
	// two passwords at a time and refuses a login that has to wait too long.
	loginEvery = 500 * time.Millisecond
	// slowPause is how long the slow client waits after every frame.
	slowPause = time.Second
	// lagEvery is the period of the client's measurement of its own delay.
	lagEvery = 50 * time.Millisecond
	// maxFrame is far above a snapshot with every asset in opportunity.
	maxFrame = 1 << 22
)

// Reasons for a hole, a time in which a stream had no state.
const (
	holeStart   = "start"
	holeRelogin = "planned_login" // excluded from the expected samples
	holeSession = "session_ended" // the server refused or closed the session
	holeTooSlow = "too_slow"      // the server gave up on a slow reader
	holeCursor  = "cursor_break"
	holeLost    = "connection_lost"
)

// The causes that end a session's context.
var (
	errRelogin      = errors.New("planned login")
	errSessionEnded = errors.New("session ended")
)

// client opens the measured streams, reads the REST snapshot and measures
// its own delay. The fields are set before run and read after it.
type client struct {
	base     string // https://host:port
	http     *http.Client
	frames   *frameCache
	accounts []*account
	streams  []*stream
	views    []topology.View
	rest     restResult
	lag      *histogram

	restEvery, reloginEvery time.Duration
	// measuring is true within the window; outside it frames only move the
	// state of the streams.
	measuring atomic.Bool
}

// account is one user. Its streams share a session, which is replaced when
// it ends.
type account struct {
	name, password string

	mu      sync.Mutex // also held during a login, so that one is enough
	session *session
}

type session struct {
	token string
	ctx   context.Context // ends with the session; its cause says why
	end   context.CancelCauseFunc
}

// stream is one WebSocket stream, reconnected until the run ends.
type stream struct {
	account  *account
	view     topology.View
	slow     bool
	follower *follower
	live     atomic.Bool // it has the state of a snapshot

	holes     []hole
	downSince time.Time
	downFor   string
}

type hole struct {
	from, to time.Time
	reason   string
}

// newClient prepares the streams of a profile over the accounts and views.
// The last streams are the slow ones.
func newClient(base string, p loadprofile.Profile, accounts []*account, views []topology.View, reloginEvery time.Duration) *client {
	c := &client{
		base: base, frames: newFrameCache(), accounts: accounts, views: views, lag: newHistogram(),
		rest:      restResult{Age: newHistogram(p.Rules.ReportShareMS, p.Rules.P95MS), Hours: map[int64]int64{}},
		restEvery: p.Clients.RestEvery, reloginEvery: reloginEvery, http: loopbackHTTP(),
	}
	for i := range p.Clients.WebSocket {
		c.streams = append(c.streams, &stream{
			account: accounts[i/p.Clients.PerAccount], view: views[i%len(views)],
			slow:     i >= p.Clients.WebSocket-p.Clients.Slow,
			follower: newFollower(p.Rules.ReportShareMS, p.Rules.P95MS),
		})
	}
	return c
}

// loopbackHTTP is a client for the stand's proxy, which has a certificate of
// its own on the loopback interface. HTTP/2 stays off: a WebSocket needs
// HTTP/1.1.
func loopbackHTTP() *http.Client {
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, MaxIdleConnsPerHost: 4,
	}}
}

// run keeps every stream connected until ctx ends. The accounts log in one
// after the other, at the start and again after reloginEvery.
func (c *client) run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, s := range c.streams {
		wg.Go(func() {
			pause(ctx, c.turn(s.account))
			c.keep(ctx, s)
		})
	}
	wg.Go(func() { c.poll(ctx) })
	wg.Go(func() { c.measureLag(ctx) })
	wg.Go(func() {
		every(ctx, c.reloginEvery, func(time.Time) {
			for i, a := range c.accounts {
				if i > 0 {
					pause(ctx, loginEvery)
				}
				a.finish(errRelogin)
			}
		})
	})
	wg.Wait()
	c.http.CloseIdleConnections()
}

// turn is how long after the start an account logs in. An account that is
// not the client's, the one of the browser, comes last.
func (c *client) turn(a *account) time.Duration {
	i := slices.Index(c.accounts, a)
	if i < 0 {
		i = len(c.accounts)
	}
	return time.Duration(i) * loginEvery
}

// live counts the streams that hold a state.
func (c *client) live() (n int) {
	for _, s := range c.streams {
		if s.live.Load() {
			n++
		}
	}
	return n
}

// offline lists the streams that hold no state, without the slow ones.
func (c *client) offline() (out []*stream) {
	for _, s := range c.streams {
		if !s.slow && !s.live.Load() {
			out = append(out, s)
		}
	}
	return out
}

// --- accounts

// signIn returns the account's session, a new one if the last has ended.
func (c *client) signIn(ctx context.Context, a *account) (*session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session != nil && a.session.ctx.Err() == nil {
		return a.session, nil
	}
	token, err := c.login(ctx, a)
	if err != nil {
		return nil, err
	}
	s := &session{token: token}
	s.ctx, s.end = context.WithCancelCause(ctx)
	a.session = s
	return s, nil
}

// finish ends the current session, and with it the account's streams.
func (a *account) finish(cause error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session != nil {
		a.session.end(cause)
	}
}

func (c *client) login(ctx context.Context, a *account) (string, error) {
	body, err := json.Marshal(map[string]string{"username": a.name, "password": a.password})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	defer resp.Body.Close()
	for _, cookie := range resp.Cookies() {
		if resp.StatusCode/100 == 2 && cookie.Name == access.SecureCookie {
			return cookie.Value, nil
		}
	}
	return "", fmt.Errorf("login: status %d", resp.StatusCode)
}

func (s *session) header() http.Header {
	return http.Header{"Cookie": {access.SecureCookie + "=" + s.token}}
}

// addRule creates a shared alert rule that every signal of a view meets.
func (c *client) addRule(ctx context.Context, admin *session, v topology.View) error {
	body, err := json.Marshal(map[string]any{
		"preset_version": v.PresetVersion, "requested_quote": v.RequestedQuote, "assets": []string{},
		"metric": "net_profit_quote", "threshold": "0.01",
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/admin/rules", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = admin.header()
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("create an alert rule: status %d", resp.StatusCode)
	}
	return nil
}

// --- streams

func (c *client) keep(ctx context.Context, s *stream) {
	s.downSince, s.downFor = time.Now(), holeStart
	for ctx.Err() == nil {
		attempt := time.Now()
		reason, err := c.follow(ctx, s)
		if ctx.Err() != nil {
			break
		}
		if s.live.CompareAndSwap(true, false) {
			s.downSince, s.downFor = time.Now(), reason
		} else if s.downFor == holeRelogin && reason != holeRelogin {
			// The login was planned, this failure was not.
			s.holes = append(s.holes, hole{s.downSince, attempt, s.downFor})
			s.downSince, s.downFor = attempt, reason
		}
		if reason == holeRelogin {
			continue
		}
		if !s.slow {
			log.Printf("a stream ended (%s): %v", reason, err)
		}
		pause(ctx, retryAfter)
	}
	if !s.live.Load() {
		s.holes = append(s.holes, hole{s.downSince, time.Now(), s.downFor})
	}
}

// follow reads one connection until it ends and says why it did.
func (c *client) follow(ctx context.Context, s *stream) (reason string, err error) {
	sess, err := c.signIn(ctx, s.account)
	if err != nil {
		return holeLost, err
	}
	s.follower.connecting()
	query := url.Values{"preset_version": {s.view.PresetVersion}, "requested_quote": {s.view.RequestedQuote}}
	asked := time.Now()
	dialCtx, cancel := context.WithTimeout(sess.ctx, dialTimeout)
	conn, resp, err := websocket.Dial(dialCtx, "wss"+strings.TrimPrefix(c.base, "https")+"/v1/stream?"+query.Encode(),
		&websocket.DialOptions{HTTPClient: c.http, HTTPHeader: sess.header()})
	cancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			sess.end(errSessionEnded)
		}
		return endReason(sess, err), err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxFrame)
	for {
		_, raw, err := conn.Read(sess.ctx)
		at := time.Now()
		if err != nil {
			if websocket.CloseStatus(err) == access.CloseRevoked {
				sess.end(errSessionEnded)
			}
			return endReason(sess, err), err
		}
		counted := c.measuring.Load()
		fr, err := c.frames.decode(raw)
		if err != nil {
			if counted {
				s.follower.events.Invalid++
			}
			return holeLost, err
		}
		if !s.follower.receive(fr, asked, at, counted) {
			return holeCursor, fmt.Errorf("frame with cursor %d does not follow", fr.Cursor)
		}
		if !s.live.Load() {
			s.holes = append(s.holes, hole{s.downSince, at, s.downFor})
			s.live.Store(true)
		}
		if s.slow {
			pause(sess.ctx, slowPause)
		}
	}
}

// endReason names the end of a connection. The end of the session comes
// first: it also breaks the connections.
func endReason(s *session, err error) string {
	switch cause := context.Cause(s.ctx); {
	case errors.Is(cause, errRelogin):
		return holeRelogin
	case errors.Is(cause, errSessionEnded):
		return holeSession
	case websocket.CloseStatus(err) == websocket.StatusPolicyViolation:
		return holeTooSlow
	}
	return holeLost
}

// loginTime is the time within a window that planned logins excuse. An
// attempt that hangs instead of failing excuses no more than loginWithin.
func loginTime(holes []hole, from, to time.Time) (total time.Duration) {
	for _, h := range holes {
		if h.reason == holeRelogin {
			end := h.to
			if latest := h.from.Add(loginWithin); end.After(latest) {
				end = latest
			}
			total += overlap(from, to, h.from, end)
		}
	}
	return total
}

// overlap is the length of the time that two intervals share.
func overlap(from, to, a, b time.Time) time.Duration {
	if a.Before(from) {
		a = from
	}
	if b.After(to) {
		b = to
	}
	return max(0, b.Sub(a))
}

// --- REST

// restResult is what the REST poller saw in the window. Age is the age of
// the newest book of an answer.
type restResult struct {
	Age     *histogram      `json:"age"`
	Hours   map[int64]int64 `json:"-"` // answers by hour of the Unix epoch
	polls   []poll
	Answers int64 `json:"answers"`
	// Empty answers hold no current signal.
	Empty        int64 `json:"empty"`
	Errors       int64 `json:"errors"`
	ExpiredShown int64 `json:"expired_shown"`
	// CurrentShare is the share of the expected current signals that the
	// answers held; null when no time counts.
	CurrentShare *float64 `json:"current_share"`
}

// poll is one answer: when it was due, and how many of its signals were
// current when it arrived.
type poll struct {
	due     time.Time
	current int
}

// currentShare compares the answers of a window with one answer of expected
// signals every period. A request that failed or was not made counts as an
// answer without signals. The excused intervals do not count.
func currentShare(polls []poll, from, to time.Time, period time.Duration, expected int, excused []interval) *float64 {
	due, got := 0, 0
	for at := from; at.Before(to); at = at.Add(period) {
		if !within(at, excused) {
			due++
		}
	}
	for _, p := range polls {
		if !within(p.due, excused) {
			got += min(p.current, expected)
		}
	}
	if due == 0 || expected == 0 {
		return nil
	}
	return ptr(min(1, float64(got)/float64(due*expected)))
}

// poll reads the snapshot of one view after the other.
func (c *client) poll(ctx context.Context) {
	turn := 0
	every(ctx, c.restEvery, func(due time.Time) {
		view := c.views[turn%len(c.views)]
		turn++
		fr, asked, at, err := c.read(ctx, view)
		if !c.measuring.Load() || ctx.Err() != nil {
			return
		}
		if err != nil {
			c.rest.Errors++
			log.Printf("the REST snapshot failed: %v", err)
			return
		}
		c.rest.Answers++
		c.rest.Hours[at.Unix()/3600]++
		c.rest.ExpiredShown += expired(fr.Signals, asked)
		c.rest.polls = append(c.rest.polls, poll{due, len(fr.Signals) - int(expired(fr.Signals, at))})
		if len(fr.Signals) == 0 {
			c.rest.Empty++
			return
		}
		var newest int64
		for _, s := range fr.Signals {
			newest = max(newest, s.Buy.SourceTimeMS, s.Sell.SourceTimeMS)
		}
		c.rest.Age.add(at.Sub(time.UnixMilli(newest)))
	})
}

func (c *client) read(ctx context.Context, view topology.View) (fr *frame, asked, at time.Time, err error) {
	sess, err := c.signIn(ctx, c.accounts[0])
	if err != nil {
		return nil, asked, at, err
	}
	query := url.Values{"preset_version": {view.PresetVersion}, "requested_quote": {view.RequestedQuote}}
	raw, asked, at, err := c.get(ctx, sess, "/v1/signals?"+query.Encode())
	if err != nil {
		return nil, asked, at, err
	}
	fr, err = decodeFrame(raw)
	return fr, asked, at, err
}

// get reads a document with a session. asked and at are the times just
// before the request and after the whole answer.
func (c *client) get(ctx context.Context, sess *session, path string) (raw []byte, asked, at time.Time, err error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, asked, at, err
	}
	req.Header = sess.header()
	asked = time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, asked, at, err
	}
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	at = time.Now()
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		sess.end(errSessionEnded)
	}
	return raw, asked, at, err
}

// --- the client itself

// measureLag records how much later than planned this process gets to run.
// Received frames wait as long before they are read, so this delay is the
// client's own part of every latency.
func (c *client) measureLag(ctx context.Context) {
	t := time.NewTimer(lagEvery)
	defer t.Stop()
	for due := time.Now().Add(lagEvery); ; due = time.Now().Add(lagEvery) {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if c.measuring.Load() {
			c.lag.add(time.Since(due))
		}
		t.Reset(lagEvery)
	}
}

// ownCPU is the CPU time this process has used.
func ownCPU() time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// every calls do at each period until ctx ends. A call that takes longer
// skips periods.
func every(ctx context.Context, period time.Duration, do func(time.Time)) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case at := <-t.C:
			do(at)
		}
	}
}

func pause(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
