package notify

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

// testToken is a syntactically valid, synthetic bot token.
var testToken = "123456:" + strings.Repeat("s", 35)

// testChannel is the configured channel of the membership tests.
const testChannel int64 = -1001

// fakeClock is a manual clock: Sleep advances it instead of waiting, and
// onSleep (when set) runs during the sleep, as if the world moved on.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	onSleep func()
}

func newFakeClock() *fakeClock {
	// Ahead of PostgreSQL's now(), so rows inserted with now() are due.
	return &fakeClock{now: time.Now().Add(time.Second)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	c.mu.Lock()
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	c.Advance(d)
	return ctx.Err()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// tg is the Telegram side of one leader term against the fake Bot API,
// on a fake clock and an always-valid term.
type tg struct {
	*fixture
	fake    *telegramtest.Fake
	clock   *fakeClock
	lease   *Lease
	send    *sender
	members *membership
	checks  *checks
	logs    *logBuffer
}

func newTG(t *testing.T, f *fixture) *tg {
	t.Helper()
	return newTGWith(t, f, nil)
}

// newTGWith uses transport (nil for the default) for the bot's HTTP calls.
func newTGWith(t *testing.T, f *fixture, transport http.RoundTripper) *tg {
	t.Helper()
	fake := telegramtest.New()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	logs := &logBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	bot, err := telegram.NewClient(telegram.Config{Token: testToken, APIURL: server.URL, Transport: transport,
		ErrorsHandler: telegram.NewErrorsHandler(logger)})
	if err != nil {
		t.Fatal(err)
	}
	h := &tg{fixture: f, fake: fake, clock: newFakeClock(), logs: logs}
	var stale atomic.Int64
	h.lease = newLease(time.Now(), time.Hour, &stale, logger)
	h.send = newSender(f.db, bot, h.lease, h.clock, 6, "https://arb.example", newDeliveryMetrics(), logger)
	h.members = newMembership(f.db, bot, h.send, logger)
	h.checks = &checks{send: h.send, members: h.members, clock: h.clock, logger: logger}
	if _, err := h.send.probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	return h
}

// dispatch runs one dispatch and waits for its sends.
func (h *tg) dispatch(t *testing.T) {
	t.Helper()
	var g errgroup.Group
	g.SetLimit(h.send.workers)
	if err := h.send.dispatch(t.Context(), &g); err != nil {
		t.Fatal(err)
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
}

// sweep runs one outbox sweep on the fake clock.
func (h *tg) sweep(t *testing.T) {
	t.Helper()
	o := &outbox{q: notifydb.New(h.db), clock: h.clock, metrics: h.send.metrics, logger: slog.New(slog.NewTextHandler(testWriter{t}, nil))}
	if err := o.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (h *tg) reconcile(t *testing.T) {
	t.Helper()
	if err := h.members.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// sends is the number of messages the fake received.
func (h *tg) sends() int { return h.fake.Count("sendMessage") }

// exec runs statements as arb_notifier.
func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// execApp runs statements as arb_api (the API's privileges).
func (f *fixture) execApp(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.app.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// account is the Telegram account (and private chat) bound to the user.
func (f *fixture) account(t *testing.T, user pgtype.UUID) int64 {
	t.Helper()
	return f.count(t, `SELECT telegram_user_id FROM arb.telegram_bindings WHERE user_id = $1`, user)
}

func (f *fixture) grant(t *testing.T, user pgtype.UUID, scope string) {
	t.Helper()
	f.execApp(t, `INSERT INTO arb.grants (user_id, scope) VALUES ($1, $2)`, user, scope)
}

// deliveryOf runs an upsert of episode through the consumer, creating a
// delivery for every matching rule, with the given expiry (0: a minute).
func (f *fixture) deliveryOf(t *testing.T, h *harness, seq *uint64, episode string, expiresAt int64) {
	t.Helper()
	*seq++
	h.handle(t, upsertEvent(t, "1", episode, 1, "4", expiresAt), *seq)
}

// startConsumer is a consumer past the partition's first marker.
func (f *fixture) startConsumer(t *testing.T) (*harness, *uint64) {
	t.Helper()
	h := f.consumer(t)
	h.handle(t, markerEvent(t, 1), 1)
	seq := uint64(1)
	return h, &seq
}

// bindingToken issues a binding token for the user, as the API does.
func (f *fixture) bindingToken(t *testing.T, user pgtype.UUID, ttl time.Duration) string {
	t.Helper()
	token := "arbt_" + strings.Repeat("t", 20) + time.Now().Format("150405.000000000")
	sum := sha256.Sum256([]byte(token))
	f.execApp(t, `INSERT INTO arb.telegram_binding_tokens (token_hash, user_id, created_at, expires_at)
		VALUES ($1, $2, now(), now() + $3::interval)`, sum[:], user, ttl.String())
	return token
}

// channel configures testChannel with checked rights.
func (f *fixture) channel(t *testing.T) {
	t.Helper()
	f.execApp(t, `UPDATE arb.telegram_settings SET channel_chat_id = $1, updated_at = now() WHERE id = 1`, testChannel)
	f.exec(t, `UPDATE arb.telegram_settings SET rights_ok = true, rights_checked_at = clock_timestamp() WHERE id = 1`)
}

func (f *fixture) value(t *testing.T, query string, args ...any) string {
	t.Helper()
	var v string
	if err := f.db.QueryRow(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
