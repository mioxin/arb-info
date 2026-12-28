package notify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

const otherEpisode = "1.BTC.fees-v1.1000-b"

// oneDelivery creates a user with a rule and one due delivery of
// testEpisode valid until expiresAt (0: a minute), and the Telegram side.
func oneDelivery(t *testing.T, expiresAt int64) (*tg, int64) {
	t.Helper()
	f := newFixture(t)
	u := f.user(t)
	f.rule(t, u, "1", "0")
	c, seq := f.startConsumer(t)
	f.deliveryOf(t, c, seq, testEpisode, expiresAt)
	return newTG(t, f), f.account(t, u)
}

func (f *fixture) onlyState(t *testing.T) string {
	t.Helper()
	d := f.deliveries(t)
	if len(d) != 1 {
		t.Fatalf("%d deliveries, want 1", len(d))
	}
	return d[0].State
}

func (f *fixture) appCount(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.app.QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A send records Telegram's message ID and the latency; the text carries
// the validity time, the signal link and the delivery reference.
func TestSenderSends(t *testing.T) {
	h, chat := oneDelivery(t, 0)
	h.dispatch(t)
	if got := h.onlyState(t); got != "sent" {
		t.Fatalf("state %s, want sent", got)
	}
	checkEnded(t, h.send.metrics, map[string]float64{"sent": 1})
	if n := h.count(t, `SELECT count(*) FROM arb.notify_deliveries
		WHERE telegram_message_id IS NOT NULL AND sent_at IS NOT NULL AND latency_ms >= 0 AND chat_id = $1`, chat); n != 1 {
		t.Fatal("message ID, sent time, latency or chat not recorded")
	}
	calls := h.fake.Calls()
	send := calls[len(calls)-1]
	id := h.deliveries(t)[0].ID
	for _, want := range []string{"valid until", "UTC", fmt.Sprintf("ref D%d", id),
		"https://arb.example/#/signals/" + url.PathEscape(testEpisode), "Net profit 4 USDT"} {
		if send.Method != "sendMessage" || send.ChatID != chat || !strings.Contains(send.Text, want) {
			t.Fatalf("message %q to %d lacks %q", send.Text, send.ChatID, want)
		}
	}
}

// The limiters are taken before the claim: a delivery that expires while
// the sender waits for its global token is never sent.
func TestSenderLimiterPastExpiry(t *testing.T) {
	h, _ := oneDelivery(t, time.Now().Add(5*time.Second).UnixMilli())
	for range 5 * globalPerSecond { // the next token is 5 s away
		h.send.limits.reserveGlobal(h.clock.Now())
	}
	h.dispatch(t)
	h.sweep(t)
	if got := h.onlyState(t); got != "expired" || h.sends() != 0 {
		t.Fatalf("state %s after %d sends, want expired after none", got, h.sends())
	}
}

// A grant revoked while the sender waits for its token stops the send.
func TestSenderRevokedDuringWait(t *testing.T) {
	h, _ := oneDelivery(t, 0)
	user := h.value(t, `SELECT user_id::text FROM arb.notify_deliveries`)
	for range globalPerSecond {
		h.send.limits.reserveGlobal(h.clock.Now())
	}
	h.clock.onSleep = func() { h.execApp(t, `DELETE FROM arb.grants WHERE user_id = $1 AND scope = 'bot'`, user) }
	h.dispatch(t)
	h.sweep(t)
	if got := h.onlyState(t); got != "revoked" || h.sends() != 0 {
		t.Fatalf("state %s after %d sends, want revoked after none", got, h.sends())
	}
}

// A 429 longer than the signal's validity always waits; the consumer's
// refresh of the expiry keeps a live opportunity sendable, and without it
// the delivery expires with no further call.
func TestSenderRetryAfter(t *testing.T) {
	for _, refreshed := range []bool{true, false} {
		t.Run(fmt.Sprintf("refreshed=%v", refreshed), func(t *testing.T) {
			f := newFixture(t)
			f.rule(t, f.user(t), "1", "0")
			c, seq := f.startConsumer(t)
			f.deliveryOf(t, c, seq, testEpisode, time.Now().Add(2500*time.Millisecond).UnixMilli())
			h := newTG(t, f)
			h.fake.Queue(telegramtest.Fault{Method: "sendMessage", Status: 429, Description: "Too Many Requests: retry after 3", RetryAfter: 3})
			h.dispatch(t)
			if got := h.onlyState(t); got != "retry_wait" {
				t.Fatalf("state %s, want retry_wait", got)
			}
			if refreshed {
				*seq++
				c.handle(t, upsertEvent(t, "1", testEpisode, 2, "5", time.Now().Add(time.Minute).UnixMilli()), *seq)
			}
			h.clock.Advance(time.Second)
			h.dispatch(t) // still paused, not yet due
			h.clock.Advance(2500 * time.Millisecond)
			h.dispatch(t)
			h.sweep(t)
			want, calls := "expired", 1
			if refreshed {
				want, calls = "sent", 2
			}
			if got := h.onlyState(t); got != want || h.sends() != calls {
				t.Fatalf("state %s after %d sends, want %s after %d", got, h.sends(), want, calls)
			}
		})
	}
}

// A response lost after the request was written is unknown, recorded
// once, and never resent.
func TestSenderLostResponse(t *testing.T) {
	h, _ := oneDelivery(t, 0)
	h.fake.Queue(telegramtest.Fault{Method: "sendMessage", Lost: true})
	h.dispatch(t)
	for range 3 {
		h.clock.Advance(20 * time.Second)
		h.dispatch(t)
		h.sweep(t)
	}
	if got := h.onlyState(t); got != "unknown" || h.sends() != 1 {
		t.Fatalf("state %s after %d recorded messages, want unknown after 1", got, h.sends())
	}
}

// failSends fails the first n sendMessage requests before writing them,
// as a refused dial does.
type failSends struct {
	n    atomic.Int32
	next http.RoundTripper
}

func (f *failSends) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/sendMessage") && f.n.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	return f.next.RoundTrip(r)
}

// A dial failure is retried after a backoff and then sent; one that
// keeps failing spends the attempt budget and fails.
func TestSenderDialFailure(t *testing.T) {
	for _, failures := range []int32{1, maxAttempts} {
		t.Run(fmt.Sprintf("failures=%d", failures), func(t *testing.T) {
			f := newFixture(t)
			f.rule(t, f.user(t), "1", "0")
			c, seq := f.startConsumer(t)
			f.deliveryOf(t, c, seq, testEpisode, time.Now().Add(10*time.Minute).UnixMilli())
			transport := &failSends{next: http.DefaultTransport}
			transport.n.Store(failures)
			h := newTGWith(t, f, transport)
			for range maxAttempts + 1 {
				h.dispatch(t)
				h.clock.Advance(retryBackoffMax + time.Second)
				h.sweep(t)
			}
			want, sends := "sent", 1
			if failures == maxAttempts {
				want, sends = "failed", 0
			}
			if got := h.onlyState(t); got != want || h.sends() != sends {
				t.Fatalf("state %s after %d messages, want %s after %d", got, h.sends(), want, sends)
			}
			if want == "failed" && h.value(t, `SELECT last_error FROM arb.notify_deliveries`) != "retries_exhausted" {
				t.Fatal("exhausted attempts not recorded")
			}
		})
	}
}

// A send cut off by the end of the term before its request was written
// goes back to pending with its attempt returned.
func TestSenderTermEndBeforeWrite(t *testing.T) {
	f := newFixture(t)
	f.rule(t, f.user(t), "1", "0")
	c, seq := f.startConsumer(t)
	f.deliveryOf(t, c, seq, testEpisode, 0)
	ctx, cancel := context.WithCancel(t.Context())
	h := newTGWith(t, f, endTerm{cancel: cancel})
	var g errgroup.Group
	if err := h.send.dispatch(ctx, &g); err != nil {
		t.Fatal(err)
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
	if got, attempts := h.onlyState(t), h.count(t, `SELECT attempts FROM arb.notify_deliveries`); got != "pending" || attempts != 0 {
		t.Fatalf("state %s with %d attempts, want pending with 0", got, attempts)
	}
}

// In a stale term, whose liveness is unproven, nothing is claimed or sent.
func TestSenderStaleTerm(t *testing.T) {
	h, _ := oneDelivery(t, 0)
	var stale atomic.Int64
	h.send.lease = newLease(time.Now().Add(-time.Hour), staleAfter, &stale, h.send.logger)
	h.dispatch(t)
	if got := h.onlyState(t); got != "pending" || h.sends() != 0 {
		t.Fatalf("state %s after %d sends, want pending after none", got, h.sends())
	}
}

// endTerm ends the term while a sendMessage is being dialed.
type endTerm struct{ cancel context.CancelFunc }

func (e endTerm) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/sendMessage") {
		e.cancel()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A rejected token halts the sender with the row back to pending and no
// unknown outcome; once Telegram accepts the token again, the next probe
// resumes sending without a restart.
func TestSenderHaltAndResume(t *testing.T) {
	// The longest way to the resumed send: the wait for the probe, its poll
	// and call, then the dispatch and the send.
	if longest := haltedProbeEvery + checkPoll + outboxTick + 2*telegram.SendTimeout; longest > time.Minute {
		t.Errorf("sending may resume only after %s, want at most a minute", longest)
	}
	start := time.Now()
	h, _ := oneDelivery(t, time.Now().Add(10*time.Minute).UnixMilli())
	if err := h.checks.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.fake.Queue(telegramtest.Fault{Status: 401, Description: "Unauthorized", Times: -1})
	h.dispatch(t)
	if got := h.onlyState(t); got != "pending" || h.send.running.Load() {
		t.Fatalf("state %s, running %v; want pending and halted", got, h.send.running.Load())
	}
	if h.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE attempts = 0`) != 1 ||
		h.value(t, `SELECT sender_state FROM arb.telegram_settings`) != senderHalted {
		t.Fatal("attempt not returned or halt not recorded")
	}
	h.clock.Advance(staleSendAfter + time.Second)
	h.dispatch(t)
	h.sweep(t)
	if got := h.onlyState(t); got != "pending" {
		t.Fatalf("state %s while halted, want pending", got)
	}
	h.fake.Clear()
	if err := h.checks.tick(t.Context()); err != nil || h.send.running.Load() {
		t.Fatalf("resumed before the next probe: %v", err)
	}
	h.clock.Advance(haltedProbeEvery)
	if err := h.checks.tick(t.Context()); err != nil || !h.send.running.Load() {
		t.Fatalf("not resumed: %v", err)
	}
	h.dispatch(t)
	if got := h.onlyState(t); got != "sent" || h.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE state = 'unknown'`) != 0 {
		t.Fatalf("state %s after resume, want sent", got)
	}
	for _, action := range []string{"telegram.sender.halted", "telegram.sender.resumed"} {
		if h.appCount(t, `SELECT count(*) FROM arb.access_audit WHERE action = $1 AND at >= $2`, action, start) == 0 {
			t.Fatalf("%s not audited", action)
		}
	}
}

// A chat that is not ready never holds up the chats behind it: with A's
// second delivery due but inside A's one-second interval, a newer
// delivery to C goes out in the same dispatch, and A's follows once its
// interval has passed.
func TestSenderHeadOfLine(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.user(t), f.user(t), f.user(t)
	f.rule(t, a, "1", "0")
	f.rule(t, a, "1", "0")
	f.rule(t, b, "1", "0")
	consumer, seq := f.startConsumer(t)
	f.deliveryOf(t, consumer, seq, testEpisode, 0)
	h := newTG(t, f)
	sentTo := func(user pgtype.UUID) int64 {
		return h.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE state = 'sent' AND chat_id = $1`, f.account(t, user))
	}
	h.dispatch(t)
	if sentTo(a) != 1 || sentTo(b) != 1 {
		t.Fatal("B waited for A, or A was not sent")
	}
	h.clock.Advance(500 * time.Millisecond)
	f.rule(t, c, "1", "0")
	// A consumer with a fresh rule cache creates C's delivery, newer than
	// A's second.
	f.deliveryOf(t, f.consumer(t), seq, otherEpisode, 0)
	h.dispatch(t)
	if sentTo(c) != 1 {
		t.Fatal("C waited behind A's chat")
	}
	if sentTo(a) != 1 {
		t.Fatal("A's second delivery sent inside its chat's interval")
	}
	h.clock.Advance(500 * time.Millisecond)
	h.dispatch(t)
	if sentTo(a) != 2 {
		t.Fatal("A's second delivery not sent after one second")
	}
}

// A chat never has two sends in flight: while A's first send hangs, its
// second delivery stays pending through later dispatches, even after the
// chat's interval has passed, and goes out once the first has finished.
func TestSenderOneSendPerChat(t *testing.T) {
	f := newFixture(t)
	u := f.user(t)
	f.rule(t, u, "1", "0")
	f.rule(t, u, "1", "0")
	consumer, seq := f.startConsumer(t)
	f.deliveryOf(t, consumer, seq, testEpisode, 0)
	h := newTG(t, f)
	h.fake.Queue(telegramtest.Fault{Method: "sendMessage", DelayMS: 1500})
	state := func(s string) int64 {
		return h.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE state = $1`, s)
	}
	var first errgroup.Group
	first.SetLimit(h.send.workers)
	if err := h.send.dispatch(t.Context(), &first); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "the first send in flight", func() bool { return h.fake.Count("sendMessage") == 1 })
	for range 3 {
		h.clock.Advance(2 * privateInterval)
		h.dispatch(t)
		if state("sending") != 1 || state("pending") != 1 {
			t.Fatalf("%d sending and %d pending while the first send is in flight, want 1 and 1", state("sending"), state("pending"))
		}
	}
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	h.dispatch(t)
	if state("sent") != 2 || h.fake.MaxInFlight() != 1 {
		t.Fatalf("%d sent with up to %d concurrent calls for the chat, want 2 and 1", state("sent"), h.fake.MaxInFlight())
	}
}

// Thirty chats at 200 ms per call are all sent in about 1.5 s by six
// workers (one send per chat is TestSenderOneSendPerChat's).
func TestSenderThroughput(t *testing.T) {
	f := newFixture(t)
	for range 30 {
		f.rule(t, f.user(t), "1", "0")
	}
	c, seq := f.startConsumer(t)
	f.deliveryOf(t, c, seq, testEpisode, 0)
	h := newTG(t, f)
	h.send.clock = systemClock{}
	h.fake.Queue(telegramtest.Fault{Method: "sendMessage", DelayMS: 200, Times: 30})
	start := time.Now()
	h.dispatch(t)
	elapsed := time.Since(start)
	t.Logf("30 chats sent in %s", elapsed)
	if n := h.count(t, `SELECT count(*) FROM arb.notify_deliveries WHERE state = 'sent'`); n != 30 || elapsed > 1700*time.Millisecond {
		t.Fatalf("%d sent in %s, want 30 in about 1.5 s", n, elapsed)
	}
}

// Two pending deliveries of one rule and route: the first is sent and the
// second suppressed at send time; when the first is superseded before its
// claim, the second is sent.
func TestSenderSendTimeSuppression(t *testing.T) {
	for _, superseded := range []bool{false, true} {
		t.Run(fmt.Sprintf("superseded=%v", superseded), func(t *testing.T) {
			f := newFixture(t)
			f.rule(t, f.user(t), "1", "0")
			c, seq := f.startConsumer(t)
			f.deliveryOf(t, c, seq, testEpisode, 0)
			f.deliveryOf(t, c, seq, otherEpisode, 0)
			if superseded {
				*seq++
				c.handle(t, withdrawEvent(t, "1", testEpisode, 2), *seq)
			}
			h := newTG(t, f)
			for range 2 {
				h.dispatch(t)
				h.clock.Advance(time.Second)
				h.sweep(t)
			}
			want := map[string]string{testEpisode: "sent", otherEpisode: "suppressed"}
			if superseded {
				want = map[string]string{testEpisode: "superseded", otherEpisode: "sent"}
			}
			for _, d := range h.deliveries(t) {
				if d.State != want[d.EpisodeID] {
					t.Errorf("%s: %s, want %s", d.EpisodeID, d.State, want[d.EpisodeID])
				}
			}
			if h.sends() != 1 {
				t.Fatalf("%d messages, want 1", h.sends())
			}
		})
	}
}

// 403 fails the delivery and blocks the binding; "not enough rights" on
// the channel fails it and marks the rights lost.
func TestSenderRejected(t *testing.T) {
	t.Run("blocked", func(t *testing.T) {
		h, chat := oneDelivery(t, 0)
		h.fake.Queue(telegramtest.Fault{Method: "sendMessage", Status: 403, Description: "Forbidden: bot was blocked by the user"})
		h.dispatch(t)
		if got := h.onlyState(t); got != "failed" || h.value(t, `SELECT last_error FROM arb.notify_deliveries`) != "bot_blocked" {
			t.Fatalf("state %s, want failed (bot_blocked)", got)
		}
		if h.value(t, `SELECT state FROM arb.telegram_bindings WHERE chat_id = $1`, chat) != "blocked" {
			t.Fatal("binding not blocked")
		}
		checkEnded(t, h.send.metrics, map[string]float64{"blocked": 1})
	})
	t.Run("private chat gone", func(t *testing.T) {
		h, chat := oneDelivery(t, 0)
		h.fake.Queue(telegramtest.Fault{Method: "sendMessage", Status: 400, Description: "Bad Request: chat not found"})
		h.dispatch(t)
		if got := h.onlyState(t); got != "failed" ||
			h.value(t, `SELECT state FROM arb.telegram_bindings WHERE chat_id = $1`, chat) != "blocked" {
			t.Fatalf("state %s, want failed with the binding blocked", got)
		}
		checkEnded(t, h.send.metrics, map[string]float64{"blocked": 1})
	})
	t.Run("channel rights", func(t *testing.T) {
		f := newFixture(t)
		f.channel(t)
		f.execApp(t, `INSERT INTO arb.notify_rules (target, preset_version, requested_quote, metric, threshold)
			VALUES ('channel', 'fees-v1', '1000', 'net_profit_quote', 1)`)
		c, seq := f.startConsumer(t)
		f.deliveryOf(t, c, seq, testEpisode, 0)
		h := newTG(t, f)
		h.fake.Queue(telegramtest.Fault{Method: "sendMessage", Status: 400,
			Description: "Bad Request: not enough rights to send text messages to the chat"})
		h.dispatch(t)
		if got := h.onlyState(t); got != "failed" {
			t.Fatalf("state %s, want failed", got)
		}
		if h.value(t, `SELECT rights_ok::text || ' ' || coalesce(rights_error, '') FROM arb.telegram_settings`) !=
			"false rejected: Bad Request: not enough rights to send text messages to the chat" {
			t.Fatal("lost rights not recorded")
		}
		checkEnded(t, h.send.metrics, map[string]float64{"failed": 1})
	})
}

// After a channel change the old channel's rights do not count: a delivery
// waits, neither sent nor revoked, until the new channel is checked. The
// notifier's clock, ten minutes ahead here, does not matter.
func TestSenderWaitsForRightsOfNewChannel(t *testing.T) {
	const next = testChannel - 1
	f := newFixture(t)
	f.channel(t)
	f.execApp(t, `INSERT INTO arb.notify_rules (target, preset_version, requested_quote, metric, threshold)
		VALUES ('channel', 'fees-v1', '1000', 'net_profit_quote', 1)`)
	c, seq := f.startConsumer(t)
	f.deliveryOf(t, c, seq, testEpisode, time.Now().Add(time.Hour).UnixMilli())
	h := newTG(t, f)
	h.clock.Advance(10 * time.Minute)
	if err := h.members.checkRights(t.Context(), mustProbe(t, h)); err != nil {
		t.Fatal(err)
	}
	f.execApp(t, `UPDATE arb.telegram_settings SET channel_chat_id = $1, updated_at = clock_timestamp()`, next)
	h.sweep(t)
	h.dispatch(t)
	if got := h.onlyState(t); got != "pending" || h.sends() != 0 {
		t.Fatalf("before the check of the new channel: state %s, %d sends", got, h.sends())
	}
	if err := h.members.checkRights(t.Context(), mustProbe(t, h)); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(5 * time.Second) // the channel's rate limit
	h.dispatch(t)
	if got := h.value(t, `SELECT state || ' ' || chat_id::text FROM arb.notify_deliveries`); got != fmt.Sprintf("sent %d", next) || h.sends() != 1 {
		t.Fatalf("after the check: %s, %d sends", got, h.sends())
	}
}

// An outcome write of a stale claim (another attempt number or start)
// changes nothing.
func TestSenderStaleOutcome(t *testing.T) {
	h, _ := oneDelivery(t, 0)
	started := h.clock.Now().Add(-time.Second)
	h.exec(t, `UPDATE arb.notify_deliveries SET state = 'sending', attempts = 2, attempt_started_at = $1`, started)
	id := h.deliveries(t)[0].ID
	stale := []claim{{id: id}, {id: id}}
	stale[0].Attempts, stale[0].AttemptStartedAt = 1, timestamptz(started)
	stale[1].Attempts, stale[1].AttemptStartedAt = 2, timestamptz(started.Add(-time.Second))
	for _, c := range stale {
		if err := h.send.finish(t.Context(), c, outcome{state: "sent", messageID: 9}); err != nil {
			t.Fatal(err)
		}
		if got := h.onlyState(t); got != "sending" {
			t.Fatalf("stale outcome wrote %s", got)
		}
	}
	checkEnded(t, h.send.metrics, nil)
}

// Only a claim older than the send timeout plus the overlap bound becomes
// unknown.
func TestSenderSweepsAbandonedSends(t *testing.T) {
	h, _ := oneDelivery(t, 0)
	h.exec(t, `UPDATE arb.notify_deliveries SET state = 'sending', attempts = 1, attempt_started_at = $1`,
		h.clock.Now().Add(-staleSendAfter+time.Second))
	h.sweep(t)
	if got := h.onlyState(t); got != "sending" {
		t.Fatalf("a fresh claim became %s", got)
	}
	h.clock.Advance(2 * time.Second)
	h.sweep(t)
	if got := h.onlyState(t); got != "unknown" {
		t.Fatalf("an abandoned claim stayed %s", got)
	}
	checkEnded(t, h.send.metrics, map[string]float64{"unknown": 1})
}

func TestClassifySend(t *testing.T) {
	for _, tc := range []struct {
		err  telegram.Error
		want outcome
	}{
		{telegram.Error{Kind: telegram.RetryAfter, RetryAfter: 7 * time.Second}, outcome{state: "retry_wait", retryAfter: 7 * time.Second}},
		{telegram.Error{Kind: telegram.Retry}, outcome{state: "retry_wait", retryAfter: 4 * time.Second}},
		{telegram.Error{Kind: telegram.Halt}, outcome{state: "pending", refund: true, halt: true}},
		{telegram.Error{Kind: telegram.Forbidden}, outcome{state: "failed", reason: "bot_blocked", blocked: true, rightsLost: true}},
		{telegram.Error{Kind: telegram.Rejected, Description: "Bad Request: chat not found"}, outcome{state: "failed", blocked: true, rightsLost: true}},
		{telegram.Error{Kind: telegram.Rejected, Description: "Bad Request: message is too long"}, outcome{state: "failed"}},
		{telegram.Error{Kind: telegram.Unknown}, outcome{state: "unknown"}},
	} {
		got := classifySend(&tc.err, 3)
		if tc.want.reason == "" {
			got.reason = ""
		}
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.err.Kind, got, tc.want)
		}
	}
}

// A probe that fails for a transient reason is retried at the next poll,
// not a minute later; a rejected token is probed again after
// haltedProbeEvery, so that sending resumes within a minute.
func TestChecksRetryTransientProbe(t *testing.T) {
	h, _ := oneDelivery(t, 0)
	h.fake.Queue(telegramtest.Fault{Method: "getMe", Status: 502})
	if err := h.checks.tick(t.Context()); err == nil {
		t.Fatal("a failed probe reported success")
	}
	before := h.fake.Count("getMe")
	if err := h.checks.tick(t.Context()); err != nil || h.fake.Count("getMe") != before+1 {
		t.Fatalf("transient failure not retried: %v", err)
	}
	h.clock.Advance(checkRightsEvery)
	h.fake.Queue(telegramtest.Fault{Method: "getMe", Status: 401})
	if err := h.checks.tick(t.Context()); err == nil {
		t.Fatal("a rejected token reported success")
	}
	before = h.fake.Count("getMe")
	h.clock.Advance(haltedProbeEvery - time.Second)
	if err := h.checks.tick(t.Context()); err != nil || h.fake.Count("getMe") != before {
		t.Fatalf("a rejected token was probed again too early: %v", err)
	}
	h.clock.Advance(time.Second)
	if err := h.checks.tick(t.Context()); err != nil || !h.send.running.Load() {
		t.Fatalf("not resumed after %s: %v", haltedProbeEvery, err)
	}
}
