package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/mioxin/arb-info/internal/notify"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
	"github.com/mioxin/arb-info/internal/qaproc"
)

// Bounds of the stage 10 plan, from the fault.
const (
	leadsAfterLostLock = 3 * time.Second
	leadsAfterFreeze   = 8 * time.Second
	advancesWithin     = notify.DefaultAckWait + 8*time.Second
)

// failover runs a second notifier beside the stand's. The stand's one leads
// and loses its lock (a); then the second leads and is frozen (b), so the
// stand's leads again for the scenarios that follow. In both parts alerts
// are due at the fault: a chat takes one message per second.
func (h *harness) failover(ctx context.Context) (string, error) {
	var before int64
	if err := h.db.QueryRow(ctx, `SELECT coalesce(max(delivery_id), 0) FROM arb.notify_deliveries`).Scan(&before); err != nil {
		return "", err
	}
	own, err := newTap(h.env.telegramURL)
	if err != nil {
		return "", err
	}
	defer own.Close()
	second, err := h.startNotifier(ctx, own.url)
	if err != nil {
		return "", err
	}
	defer second.Stop()
	if err := errors.Join(hasRole(ctx, h.notifier, "leader"), hasRole(ctx, second, "standby")); err != nil {
		return "", err
	}

	a, err := h.loseLock(ctx, second)
	if err != nil {
		return "", fmt.Errorf("(a) terminated lock session: %w", err)
	}
	b, err := h.freeze(ctx, second, own)
	if err != nil {
		return a, fmt.Errorf("(b) SIGSTOP: %w", err)
	}
	once, err := h.sentOnce(ctx, before)
	return a + "; " + b + "; " + once, err
}

func (h *harness) loseLock(ctx context.Context, standby *qaproc.Process) (string, error) {
	u, err := h.subscriber(ctx, "lock")
	if err != nil {
		return "", err
	}
	rules, err := h.backlog(ctx, u)
	if err != nil {
		return "", err
	}
	was, err := status(ctx, standby)
	if err != nil {
		return "", err
	}
	fault := time.Now()
	// A standby's own attempts use the same name but hold no lock.
	tag, err := h.db.Exec(ctx, `SELECT pg_terminate_backend(a.pid) FROM pg_stat_activity a JOIN pg_locks l ON l.pid = a.pid
		WHERE a.application_name = 'arb-notifier-leader' AND l.locktype = 'advisory' AND l.granted`)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", fmt.Errorf("%d sessions held the leader's lock", tag.RowsAffected())
	}
	took, err := takesOver(ctx, standby, was, fault, leadsAfterLostLock)
	if err != nil {
		return "", err
	}
	states, err := h.settled(ctx, u, rules)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("(a) lock lost: %s; alerts due then: %s", took, states), h.stillAlerts(ctx, u)
}

func (h *harness) freeze(ctx context.Context, leader *qaproc.Process, own *tap) (string, error) {
	if own.sends(time.Time{}) == 0 {
		return "", errors.New("the leader's sends do not pass its tap")
	}
	if err := hasRole(ctx, h.notifier, "standby"); err != nil {
		return "", err
	}
	u, err := h.subscriber(ctx, "frozen")
	if err != nil {
		return "", err
	}
	// Telegram accepts the alert at once but answers late: the leader is
	// frozen while it waits for the answer.
	if err := h.control(ctx, "fault", telegramtest.Fault{Method: "sendMessage", ChatID: u.chat, DelayMS: 5000}); err != nil {
		return "", err
	}
	id, err := h.rule(ctx, u, feeLow, below)
	if err != nil {
		return "", err
	}
	was, err := status(ctx, h.notifier)
	if err != nil {
		return "", err
	}
	err = waitUntil(ctx, alertWithin, "the alert is being sent", func() error {
		sent, err := h.sends(ctx, u)
		if err == nil && len(sent) != 2 { // the first is the confirmation of the link
			err = errors.New("no call yet")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	if err := leader.Signal(syscall.SIGSTOP); err != nil {
		return "", err
	}
	frozen := time.Now()
	defer func() { _ = leader.Signal(syscall.SIGCONT) }() // or Stop would have to kill it
	if _, err := h.onlyDelivery(ctx, u, id, "sending", time.Second); err != nil {
		return "", fmt.Errorf("the leader was not frozen during the send: %w", err)
	}
	took, err := takesOver(ctx, h.notifier, was, frozen, leadsAfterFreeze)
	if err != nil {
		return "", err
	}

	waiting, err := h.subscriber(ctx, "resumed")
	if err != nil {
		return "", err
	}
	rules, err := h.backlog(ctx, waiting)
	if err != nil {
		return "", err
	}
	resumed := time.Now()
	if err := leader.Signal(syscall.SIGCONT); err != nil {
		return "", err
	}
	// It answers again, so it runs, and it has noticed that it lost the lock.
	if err := hasRole(ctx, leader, "standby"); err != nil {
		return "", err
	}
	states, err := h.settled(ctx, waiting, rules)
	if err != nil {
		return "", err
	}
	outcome, err := h.settled(ctx, u, []string{id})
	if err != nil {
		return "", err
	}
	sent, err := h.sends(ctx, waiting)
	if err != nil {
		return "", err
	}
	due := 0
	for _, c := range sent {
		if c.At.After(resumed) {
			due++
		}
	}
	observed := fmt.Sprintf("(b) frozen during a send: %s; that alert: %s; resumed after %s, then %d sends by it and %d by the leader in %s; alerts due then: %s",
		took, outcome, resumed.Sub(frozen).Round(time.Millisecond), own.sends(resumed), due, time.Since(resumed).Round(time.Millisecond), states)
	switch {
	case own.sends(resumed) != 0:
		return "", fmt.Errorf("the resumed process sent: %s", observed)
	case due == 0:
		return "", fmt.Errorf("nothing was due after the resumption: %s", observed)
	}
	return observed, errors.Join(hasRole(ctx, h.notifier, "leader"), hasRole(ctx, leader, "standby"))
}

// backlog creates more rules than the chat takes messages in the next
// seconds and returns them once the first alert is out.
func (h *harness) backlog(ctx context.Context, u user) ([]string, error) {
	var rules []string
	for range 8 {
		id, err := h.rule(ctx, u, feeLow, below)
		if err != nil {
			return nil, err
		}
		rules = append(rules, id)
	}
	return rules, waitUntil(ctx, alertWithin, "the first alert is sent", func() error {
		sent, err := h.sends(ctx, u)
		if err == nil && len(sent) < 2 {
			err = errors.New("no alert yet")
		}
		return err
	})
}

// settled waits until every rule has one alert in a final state and counts
// the states. An alert may expire while nobody leads: its validity of 5 s
// is refreshed only by the consumer.
func (h *harness) settled(ctx context.Context, u user, rules []string) (string, error) {
	var counts map[string]int
	err := waitUntil(ctx, 2*alertWithin, "every alert is settled", func() error {
		all, err := h.deliveries(ctx, u)
		if err != nil {
			return err
		}
		counts = map[string]int{}
		for _, id := range rules {
			of := ofRule(all, id)
			if len(of) != 1 {
				return fmt.Errorf("a rule has %d alerts", len(of))
			}
			switch state := of[0].State; state {
			case "sent", "unknown", "expired":
				counts[state]++
			default:
				return fmt.Errorf("D%d is %s", of[0].ID, state)
			}
		}
		return nil
	})
	return fmt.Sprintf("%d sent, %d unknown, %d expired", counts["sent"], counts["unknown"], counts["expired"]), err
}

// stillAlerts shows that the present leader serves a new rule.
func (h *harness) stillAlerts(ctx context.Context, u user) error {
	id, err := h.rule(ctx, u, feeLow, below)
	if err != nil {
		return err
	}
	_, err = h.onlyDelivery(ctx, u, id, "sent", alertWithin)
	return err
}

// sentOnce checks every alert since a delivery: at most one message for its
// reference and for its dedup key.
func (h *harness) sentOnce(ctx context.Context, since int64) (string, error) {
	calls, err := h.calls(ctx)
	if err != nil {
		return "", err
	}
	rows, err := h.db.Query(ctx, `SELECT delivery_id, format('%s/%s/%s/%s', rule_id, rule_version, episode_id, arming_revision)
		FROM arb.notify_deliveries WHERE delivery_id > $1`, since)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	perKey := map[string]int{}
	alerts, total := 0, 0
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			return "", err
		}
		n := messages(sendsOf(calls, id))
		if perKey[key] += n; n > 1 || perKey[key] > 1 {
			return "", fmt.Errorf("D%d has %d messages, its dedup key %d", id, n, perKey[key])
		}
		alerts++
		total += n
	}
	return fmt.Sprintf("%d alerts, %d messages, none twice", alerts, total), rows.Err()
}

func hasRole(ctx context.Context, p *qaproc.Process, role string) error {
	return waitUntil(ctx, alertWithin, "a notifier is "+role, func() error {
		s, err := status(ctx, p)
		if err == nil && s.Role != role {
			err = fmt.Errorf("it is %s", s.Role)
		}
		return err
	})
}

// takesOver waits until the standby leads within the bound after the fault,
// and until it has committed messages and the consumer position has passed
// that of before.
func takesOver(ctx context.Context, standby *qaproc.Process, before notifierStatus, fault time.Time, bound time.Duration) (string, error) {
	if before.ConsumerSeq == nil {
		return "", errors.New("no consumer position before the fault")
	}
	var now notifierStatus
	poll := func(within time.Duration, what string, done func() bool) (time.Duration, error) {
		err := waitUntil(ctx, time.Until(fault.Add(within)), what, func() (err error) {
			if now, err = status(ctx, standby); err == nil && !done() {
				err = fmt.Errorf("role %s, %d messages committed", now.Role, now.Committed)
			}
			return err
		})
		took := time.Since(fault)
		if err == nil && took > within { // the last status call ended too late
			err = fmt.Errorf("%s: after %s, not within %s", what, took, within)
		}
		return took.Round(time.Millisecond), err
	}
	led, err := poll(bound, "the standby leads", func() bool { return now.Role == "leader" })
	if err != nil {
		return "", err
	}
	advanced, err := poll(advancesWithin, "the standby's consumer advances", func() bool {
		return now.Committed > before.Committed && now.ConsumerSeq != nil && *now.ConsumerSeq > *before.ConsumerSeq
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("the standby led after %s and its consumer advanced after %s (sequence %d to %d)",
		led, advanced, *before.ConsumerSeq, *now.ConsumerSeq), nil
}

// tap is a proxy to the Bot API for one notifier. Telegram and the double
// see the same bot from every process; the tap tells whose call it was.
type tap struct {
	url    string
	server *http.Server
	mu     sync.Mutex
	calls  []*tapCall
}

// tapCall is one call that passed a tap.
type tapCall struct {
	method string
	at     time.Time
	ref    string // the alert a sendMessage carries, "D12"; empty for none
	status int    // of the answer; 0 before it
}

var alertRef = regexp.MustCompile(`\nref (D[0-9]+)`)

func newTap(target string) (*tap, error) {
	to, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	// Like the notifier's own transport: direct, and no send on a connection
	// Telegram may have closed. The proxy turns a connection error into a 502.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy, transport.IdleConnTimeout = nil, 10*time.Second
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(to) },
		ErrorLog:  log.New(io.Discard, "", 0), // a frozen client drops its polls
	}
	t := &tap{url: "http://" + l.Addr().String()}
	t.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := &tapCall{method: path.Base(r.URL.Path), at: time.Now()}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return // the notifier gave up its call
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if m := alertRef.FindSubmatch(body); m != nil {
			c.ref = string(m[1])
		}
		t.mu.Lock()
		t.calls = append(t.calls, c)
		t.mu.Unlock()
		proxy.ServeHTTP(&tapWriter{ResponseWriter: w, tap: t, call: c}, r)
	})}
	go func() { _ = t.server.Serve(l) }()
	return t, nil
}

func (t *tap) Close() { _ = t.server.Close() }

// tapWriter records the status of the answer to a call.
type tapWriter struct {
	http.ResponseWriter
	tap  *tap
	call *tapCall
}

func (w *tapWriter) WriteHeader(status int) {
	w.tap.mu.Lock()
	w.call.status = status
	w.tap.mu.Unlock()
	w.ResponseWriter.WriteHeader(status)
}

// count is the number of calls that match.
func (t *tap) count(match func(tapCall) bool) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, c := range t.calls {
		if match(*c) {
			n++
		}
	}
	return n
}

// sends counts the notifier's sendMessage calls after a time.
func (t *tap) sends(after time.Time) int {
	return t.count(func(c tapCall) bool { return c.method == "sendMessage" && c.at.After(after) })
}
