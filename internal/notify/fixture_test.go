package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/qaproc"
	"github.com/mioxin/arb-info/internal/signals"
)

// The PostgreSQL tests need a disposable, migrated database with both
// roles: ARB_TEST_API_DSN logs in as arb_api, ARB_TEST_NOTIFIER_DSN as
// arb_notifier. They clear the notifier tables as the superuser
// (ARB_TEST_POSTGRES_ADMIN_DSN), because the notifier may not delete from all
// of them, so they run one at a time (no t.Parallel) in this package only.
type fixture struct {
	app, db *pgxpool.Pool // arb_api, arb_notifier
	admin   *pgxpool.Pool
	cfg     Config
}

// stackNATS is the server of qa/lifecycle/run.sh.
func stackNATS(t *testing.T) qaproc.NATS {
	t.Helper()
	if os.Getenv("QA_NATS_KEYS") == "" {
		t.Skip("QA_NATS_KEYS not set")
	}
	n, err := qaproc.LoadNATS()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	appDSN, notifierDSN := os.Getenv("ARB_TEST_API_DSN"), os.Getenv("ARB_TEST_NOTIFIER_DSN")
	adminDSN := os.Getenv("ARB_TEST_POSTGRES_ADMIN_DSN")
	if appDSN == "" || notifierDSN == "" || adminDSN == "" {
		t.Skip("ARB_TEST_API_DSN, ARB_TEST_NOTIFIER_DSN and ARB_TEST_POSTGRES_ADMIN_DSN not set")
	}
	ctx := context.Background()
	f := &fixture{cfg: Config{PostgresDSN: notifierDSN, AckWait: DefaultAckWait}}
	if os.Getenv("QA_NATS_KEYS") != "" { // most tests need PostgreSQL only
		f.cfg.NATSURL, f.cfg.NATSSeed = stackNATS(t).Login(natsconn.Notifier)
	}
	var err error
	if f.app, err = pgxpool.New(ctx, appDSN); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.app.Close)
	if f.db, err = openPool(ctx, f.cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.db.Close)
	if f.admin, err = pgxpool.New(ctx, adminDSN); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.admin.Close)
	f.clear(t)
	t.Cleanup(func() { f.clear(t) })
	return f
}

// clear leaves the notifier tables as the migration created them.
func (f *fixture) clear(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `DELETE FROM arb.notify_deliveries; DELETE FROM arb.notify_rule_state;
		DELETE FROM arb.notify_consumer_offset; DELETE FROM arb.notify_partition_epochs;
		DELETE FROM arb.notify_stream_gaps; DELETE FROM arb.channel_memberships;
		UPDATE arb.telegram_bindings SET state = 'revoked' WHERE state <> 'revoked';
		UPDATE arb.telegram_settings SET rights_ok = false, rights_error = NULL, sender_state = 'disabled', sender_error = NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Exec(ctx, `DELETE FROM arb.notify_rules; UPDATE arb.telegram_settings SET channel_chat_id = NULL`); err != nil {
		t.Fatal(err)
	}
}

var userSeq atomic.Int64

// user creates an enabled member with the bot grant and an active binding.
func (f *fixture) user(t *testing.T) pgtype.UUID {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("n%d-%d", time.Now().UnixNano()%1e9, userSeq.Add(1))
	var id pgtype.UUID
	if err := f.app.QueryRow(ctx, `INSERT INTO arb.users (username, password_hash, role) VALUES ($1, 'x', 'member') RETURNING user_id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Exec(ctx, `INSERT INTO arb.grants (user_id, scope) VALUES ($1, 'bot')`, id); err != nil {
		t.Fatal(err)
	}
	tg := time.Now().UnixNano() % 1e12
	if _, err := f.db.Exec(ctx, `INSERT INTO arb.telegram_bindings (user_id, telegram_user_id, chat_id, state) VALUES ($1, $2, $2, 'active')`, id, tg); err != nil {
		t.Fatal(err)
	}
	return id
}

// rule creates a personal rule on the demo view: net profit at least
// threshold, re-armed below rearm.
func (f *fixture) rule(t *testing.T, owner pgtype.UUID, threshold, rearm string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := f.app.QueryRow(context.Background(), `INSERT INTO arb.notify_rules
		(owner_user_id, target, preset_version, requested_quote, metric, threshold, rearm_below, min_interval_s)
		VALUES ($1, 'bot', 'fees-v1', '1000', 'net_profit_quote', $2, $3, 600) RETURNING rule_id`,
		owner, threshold, rearm).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

type delivery struct {
	ID              int64
	RuleVersion     int32
	EpisodeID       string
	ArmingRevision  int64
	PayloadRevision int64
	State           string
	ExpiresAtMS     int64
	MinRemainingMS  int32
	Net             string
}

func (f *fixture) deliveries(t *testing.T) []delivery {
	t.Helper()
	rows, err := f.db.Query(context.Background(), `SELECT delivery_id, rule_version, episode_id, arming_revision,
		payload_revision, state, expires_at_ms, min_remaining_ms, payload->>'net_profit_quote'
		FROM arb.notify_deliveries ORDER BY delivery_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []delivery
	for rows.Next() {
		var d delivery
		if err := rows.Scan(&d.ID, &d.RuleVersion, &d.EpisodeID, &d.ArmingRevision, &d.PayloadRevision,
			&d.State, &d.ExpiresAtMS, &d.MinRemainingMS, &d.Net); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// harness is a consumer of one always-valid term.
type harness struct {
	*consumer
	stats    *Stats
	wakes    atomic.Int64
	refreshs atomic.Int64
	logs     *logBuffer
}

func (f *fixture) consumer(t *testing.T) *harness {
	t.Helper()
	return f.consumerFrom(t, time.Now())
}

// consumerFrom is a consumer whose term's last successful liveness check
// started at lastOK and never runs again: from long ago, the term is stale.
func (f *fixture) consumerFrom(t *testing.T, lastOK time.Time) *harness {
	t.Helper()
	h := &harness{stats: &Stats{}, logs: &logBuffer{}}
	logger := slog.New(slog.NewTextHandler(io.MultiWriter(h.logs, testWriter{t}), nil))
	lease := newLease(lastOK, time.Hour, &h.stats.StalePeriods, logger)
	cache := newRuleCache(notifydb.New(f.db), logger)
	if err := cache.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	var err error
	h.consumer, err = newConsumer(f.db, lease, cache, h.stats, func() { h.wakes.Add(1) }, func() { h.refreshs.Add(1) }, logger)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// handle runs one message and fails the test on an error.
func (h *harness) handle(t *testing.T, ev signals.Event, seq uint64) {
	t.Helper()
	if err := h.Handle(t.Context(), ev, delivered(ev, seq)); err != nil {
		t.Fatalf("handle seq %d: %v", seq, err)
	}
}

func delivered(ev signals.Event, seq uint64) signals.Delivery {
	return signals.Delivery{Subject: signals.Subject(ev.Type, "BTC"), StreamSeq: seq, Delivered: 1}
}

const testEpisode = "1.BTC.fees-v1.1000-a"

// upsertEvent is an upsert of the demo view on partition BTC under epoch,
// valid for a minute unless expiresAt says otherwise.
func upsertEvent(t testing.TB, epoch, episode string, revision int64, net string, expiresAt int64) signals.Event {
	t.Helper()
	now := time.Now().UnixMilli()
	if expiresAt == 0 {
		expiresAt = now + 60_000
	}
	leg := func(venue string) engine.Leg {
		return engine.Leg{Venue: venue, BaseAssetID: "BTC", QuoteAssetID: "USDT", SourceTimeMS: now - 100}
	}
	return decode(t, engine.Upsert{Type: signals.TypeUpsert, Epoch: epoch, Signal: engine.Signal{
		EpisodeID: episode, Revision: revision, PresetVersion: "fees-v1", RequestedQuote: "1000",
		CalculatedAtMS: now, ExpiresAtMS: expiresAt, MaxAgeMS: 2000, Buy: leg("binance"), Sell: leg("okx"),
		NetProfitQuote: net, ReturnOnPurchaseCostPct: "0.5",
	}})
}

func withdrawEvent(t testing.TB, epoch, episode string, revision int64) signals.Event {
	t.Helper()
	now := time.Now().UnixMilli()
	return decode(t, engine.Withdrawal{Type: signals.TypeWithdraw, Epoch: epoch, EpisodeID: episode,
		Revision: revision, WithdrawnAtMS: now, ExpiresAtMS: now, Reason: engine.ReasonMarketUnavailable})
}

func markerEvent(t testing.TB, epoch int64) signals.Event {
	t.Helper()
	return decode(t, signals.NewMarker("BTC", epoch, time.Now().UnixMilli()))
}

func decode(t testing.TB, v any) signals.Event {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := signals.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// logBuffer collects log output safely across goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testWriter sends log lines to the test log.
type testWriter struct{ t testing.TB }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(bytes.TrimRight(p, "\n")))
	return len(p), nil
}
