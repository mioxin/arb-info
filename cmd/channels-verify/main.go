// Command channels-verify checks the delivery faults of stage 10 (make
// qa-channels) on the stand qa/channels/run.sh has built: refused, lost,
// late and revoked alerts, a rejected bot token, the private channel, a
// notifier failover, fee parity, a replay and the integration examples.
// It runs its own arbitrage-engine and notifier, because the scenarios stop
// and restart them; the stand's must have ended. Scenarios act as users do,
// through the API and the Telegram double, and read the notifier's tables
// only for the evidence.
//
// Every secret it creates is appended to the stand's secrets file before
// its first use, for the leak scan. The command exits non-zero when any
// scenario fails.
//
// CHANNELS_ONLY=10,13 runs only those scenarios, for local work; such a run
// is no acceptance. QA_TELEGRAM_LIVE=1 adds a run against Telegram (live.go),
// QA_TELEGRAM_LIVE=guided a longer one with a person (guided.go).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/qaproc"
)

// runTimeout bounds the whole run, which takes about four minutes;
// guidedTimeout bounds one that waits for a person (guided.go).
const (
	runTimeout    = 10 * time.Minute
	guidedTimeout = 6 * time.Hour
)

type env struct {
	engineDSN, apiDSN, notifierDSN string
	natsURL, redisURL              string
	apiURL, telegramURL, webURL    string
	bin, tokenFile, secretsFile    string
	// topology has the stand's max_age_ms of 5 s; replayTopology is the
	// same with 60 s, so that replayed events are still valid.
	topology, replayTopology string
	evidence                 string
	only                     []string // scenario numbers; empty for all
	live                     *liveEnv // nil without QA_TELEGRAM_LIVE
}

// selected reports whether the scenario of that number runs.
func (e env) selected(number string) bool {
	return len(e.only) == 0 || slices.Contains(e.only, number)
}

// parseOnly reads CHANNELS_ONLY, scenario numbers separated by commas; empty
// means all. A live run that was asked for must be among them.
func parseOnly(raw string, live bool) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	only := strings.Split(raw, ",")
	for i := range only {
		only[i] = strings.TrimSpace(only[i])
	}
	if live && !slices.Contains(only, liveNumber) {
		return nil, fmt.Errorf("QA_TELEGRAM_LIVE needs scenario %s in CHANNELS_ONLY", liveNumber)
	}
	return only, nil
}

func loadEnv() (e env, err error) {
	if e.live, err = loadLive(); err != nil {
		return e, err
	}
	if e.only, err = parseOnly(os.Getenv("CHANNELS_ONLY"), e.live != nil); err != nil {
		return e, err
	}
	for name, v := range map[string]*string{
		"ENGINE_DSN": &e.engineDSN, "API_DSN": &e.apiDSN, "NOTIFIER_DSN": &e.notifierDSN, "NATS_URL": &e.natsURL, "REDIS_URL": &e.redisURL,
		"CHANNELS_API_URL": &e.apiURL, "CHANNELS_TELEGRAM_URL": &e.telegramURL, "CHANNELS_WEB_URL": &e.webURL,
		"CHANNELS_BIN": &e.bin, "TELEGRAM_BOT_TOKEN_FILE": &e.tokenFile, "CHANNELS_SECRETS": &e.secretsFile,
		"TOPOLOGY_FILE": &e.topology, "REPLAY_TOPOLOGY_FILE": &e.replayTopology, "CHANNELS_REPORT": &e.evidence,
	} {
		if *v = os.Getenv(name); *v == "" {
			return e, fmt.Errorf("%s is required", name)
		}
	}
	return e, nil
}

// result is one scenario's evidence record.
type result struct {
	Scenario string `json:"scenario"`
	Inputs   string `json:"inputs"`
	Expected string `json:"expected"`
	Observed string `json:"observed"`
	Passed   bool   `json:"passed"`
	// Skipped marks the live run without credentials: neither passed nor
	// failed.
	Skipped bool `json:"skipped,omitempty"`
}

// errSkipped is the outcome of a scenario that could not run and says so.
var errSkipped = errors.New("skipped")

type harness struct {
	env    env
	js     jetstream.JetStream
	db     *pgxpool.Pool // arb_notifier: deliveries and the consumer offset
	app    *pgxpool.Pool // arb_api: the audit, which arb_notifier cannot read
	access *access.Service

	engine, notifier *qaproc.Process
	admin            user
	// firstDelivery is the last delivery of the browser part; the evidence
	// covers the ones after it.
	firstDelivery int64
	starts        map[string]int // per service, for the log names
	// The last Telegram account and update ID used; the browser part has
	// accounts from 7,000,000 and older update IDs.
	lastAccount, lastUpdate int64
	report                  []result
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	e, err := loadEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	timeout := runTimeout
	if e.live != nil && e.live.guided {
		timeout = guidedTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	nc, err := nats.Connect(e.natsURL, nats.Name("channels-verify"))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	app, err := pgxpool.New(ctx, e.apiDSN)
	if err != nil {
		return err
	}
	defer app.Close()
	db, err := pgxpool.New(ctx, e.notifierDSN)
	if err != nil {
		return err
	}
	defer db.Close()

	h := &harness{env: e, js: js, db: db, app: app, access: access.NewService(app, access.Config{}),
		starts: map[string]int{}, lastAccount: 9_000_000, lastUpdate: time.Now().UnixMilli()}
	defer func() {
		h.engine.Stop()
		h.notifier.Stop()
		err = errors.Join(err, h.writeReport(context.WithoutCancel(ctx)))
	}()
	if err := h.start(ctx); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if !h.scenarios(ctx) {
		return errors.New("scenarios failed")
	}
	return nil
}

func (h *harness) start(ctx context.Context) error {
	if err := h.db.QueryRow(ctx, `SELECT coalesce(max(delivery_id), 0) FROM arb.notify_deliveries`).Scan(&h.firstDelivery); err != nil {
		return err
	}
	err := h.startEngine(ctx, h.env.topology)
	if err != nil {
		return err
	}
	if h.notifier, err = h.startNotifier(ctx, h.env.telegramURL); err != nil {
		return err
	}
	h.admin, err = h.member(ctx, "admin", access.RoleAdmin)
	return err
}

// record logs a scenario's outcome, keeps it as evidence and returns false
// for a failure.
func (h *harness) record(r result, err error) bool {
	if errors.Is(err, errSkipped) {
		r.Skipped = true
		log.Printf("SKIP %s: %s", r.Scenario, r.Observed)
		h.report = append(h.report, r)
		return true
	}
	if r.Passed = err == nil; err != nil {
		r.Observed = strings.TrimSpace(r.Observed + " FAILED: " + err.Error())
		log.Printf("FAIL %s: %s", r.Scenario, r.Observed)
	} else {
		log.Printf("PASS %s: %s", r.Scenario, r.Observed)
	}
	h.report = append(h.report, r)
	return r.Passed
}

// latency summarizes latency_ms of the sent alerts: the age of the content,
// from its calculation to the accepted send. A waiting alert takes over the
// values of each new revision, so this is not how long an alert waited.
type latency struct {
	Sent  int64  `json:"sent"`
	P50MS *int64 `json:"p50_ms"`
	P95MS *int64 `json:"p95_ms"`
	MaxMS *int64 `json:"max_ms"`
}

func (h *harness) latency(ctx context.Context) (latency, error) {
	var l latency
	err := h.db.QueryRow(ctx, `
		SELECT count(*), percentile_disc(0.5) WITHIN GROUP (ORDER BY latency_ms),
		       percentile_disc(0.95) WITHIN GROUP (ORDER BY latency_ms), max(latency_ms)
		FROM arb.notify_deliveries
		WHERE delivery_id > $1 AND state = 'sent'`,
		h.firstDelivery).Scan(&l.Sent, &l.P50MS, &l.P95MS, &l.MaxMS)
	return l, err
}

// stateCounts counts this run's deliveries per state.
func (h *harness) stateCounts(ctx context.Context) (map[string]int64, error) {
	counts := map[string]int64{"unknown": 0, "expired": 0, "revoked": 0}
	rows, err := h.db.Query(ctx, `SELECT state, count(*) FROM arb.notify_deliveries WHERE delivery_id > $1 GROUP BY state`, h.firstDelivery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int64
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		counts[state] = n
	}
	return counts, rows.Err()
}

func (h *harness) writeReport(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	age, err1 := h.latency(ctx)
	counts, err2 := h.stateCounts(ctx)
	revision, err3 := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	data, err4 := json.MarshalIndent(map[string]any{
		"revision":  strings.TrimSpace(string(revision)),
		"run_at":    time.Now().UTC().Format(time.RFC3339),
		"scenarios": h.report,
		"partial":   len(h.env.only) > 0,
		// latency_ms; see the type.
		"content_age_at_send": age,
		"deliveries":          counts,
	}, "", "  ")
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		return fmt.Errorf("report: %w", err)
	}
	log.Printf("telegram latency_ms (age of the content when sent, not the wait): %s", describe(age))
	log.Printf("deliveries by state: %v", counts)
	return os.WriteFile(filepath.Join(h.env.evidence, "channels-verify.json"), append(data, '\n'), 0o644)
}

func describe(l latency) string {
	if l.Sent == 0 {
		return "none sent"
	}
	return fmt.Sprintf("n=%d p50=%d ms p95=%d ms max=%d ms", l.Sent, *l.P50MS, *l.P95MS, *l.MaxMS)
}

// waitUntil polls cond every 100 ms. Cond's error says what is missing.
func waitUntil(ctx context.Context, timeout time.Duration, what string, cond func() error) error {
	return pollUntil(ctx, timeout, 100*time.Millisecond, what, cond)
}

// pollUntil is waitUntil with another period.
func pollUntil(ctx context.Context, timeout, every time.Duration, what string, cond func() error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := cond()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return fmt.Errorf("%s: interrupted: %w", what, err)
			}
			return fmt.Errorf("%s: not within %s: %w", what, timeout, err)
		case <-time.After(every):
		}
	}
}

// sleepUntil waits for t.
func sleepUntil(ctx context.Context, t time.Time) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(t)):
		return nil
	}
}
