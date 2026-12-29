// Command lifecycle-verify is the stage 6 acceptance harness. It runs the
// real arbitrage-engine and api binaries against NATS, PostgreSQL and a
// volatile Redis, feeds wall-clock synthetic books, and checks the
// lifecycle scenarios of docs/decisions/lifecycle.md. Every scenario writes
// its expected and observed result to the evidence directory; the command
// exits non-zero when any scenario fails.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/qaproc"
)

type env struct {
	nats                        qaproc.NATS
	redisURL                    string
	engineDSN, apiDSN           string
	engineBin, apiBin, topology string
	compose                     []string
	evidence                    string
}

func loadEnv() (env, error) {
	e := env{
		engineDSN: os.Getenv("ENGINE_DSN"),
		apiDSN:    os.Getenv("API_DSN"),
		redisURL:  os.Getenv("REDIS_URL"),
		engineBin: os.Getenv("ENGINE_BIN"),
		apiBin:    os.Getenv("API_BIN"),
		topology:  os.Getenv("TOPOLOGY_FILE"),
		compose:   strings.Fields(os.Getenv("QA_COMPOSE")),
		evidence:  os.Getenv("EVIDENCE_DIR"),
	}
	for name, v := range map[string]string{
		"ENGINE_DSN": e.engineDSN, "API_DSN": e.apiDSN, "REDIS_URL": e.redisURL,
		"ENGINE_BIN": e.engineBin, "API_BIN": e.apiBin, "TOPOLOGY_FILE": e.topology, "EVIDENCE_DIR": e.evidence,
	} {
		if v == "" {
			return e, fmt.Errorf("%s is required", name)
		}
	}
	if len(e.compose) == 0 {
		return e, errors.New("QA_COMPOSE is required")
	}
	var err error
	e.nats, err = qaproc.LoadNATS()
	return e, err
}

// result is one scenario's evidence record.
type result struct {
	Scenario string `json:"scenario"`
	Expected string `json:"expected"`
	Observed string `json:"observed"`
	Passed   bool   `json:"passed"`
}

type harness struct {
	env    env
	nc     *nats.Conn
	js     jetstream.JetStream
	pool   *pgxpool.Pool
	feed   *feeder
	engine *qaproc.Process
	api    *qaproc.Process
	// key is the platform key the scenarios read the API with.
	key    string
	report []result
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	e, err := loadEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	h, err := newHarness(ctx, e)
	if err != nil {
		log.Fatal(err)
	}
	failed := h.run(ctx)
	h.close()
	if err := h.writeReport(); err != nil {
		log.Fatal(err)
	}
	if failed {
		os.Exit(1)
	}
}

func newHarness(ctx context.Context, e env) (*harness, error) {
	nc, err := e.nats.Connect(ctx, nats.ReconnectBufSize(-1))
	if err != nil {
		return nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, e.engineDSN)
	if err != nil {
		return nil, err
	}
	key, err := seedReader(ctx, e.apiDSN)
	if err != nil {
		return nil, fmt.Errorf("seed API reader: %w", err)
	}
	return &harness{env: e, nc: nc, js: js, pool: pool, key: key, feed: newFeeder(nc)}, nil
}

// seedReader creates a member with the api grant and a read key through
// the access service, as an invitation and a web session would.
func seedReader(ctx context.Context, apiDSN string) (string, error) {
	pool, err := pgxpool.New(ctx, apiDSN)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	svc := access.NewService(pool, access.Config{})
	inv, err := svc.CreateInvitation(ctx, pgtype.UUID{}, access.RoleMember, []string{access.GrantAPI}, time.Hour)
	if err != nil {
		return "", err
	}
	password := rand.Text()
	user, err := svc.Register(ctx, inv.Token, "lifecycle-verify", password)
	if err != nil {
		return "", err
	}
	key, err := svc.CreateKey(ctx, access.Principal{UserID: user, Kind: access.KindSession, Grants: []string{access.GrantAPI}},
		"lifecycle-verify", []string{access.ScopeRead})
	return key.Secret, err
}

func (h *harness) close() {
	h.feed.stop()
	for _, p := range []*qaproc.Process{h.api, h.engine} {
		if p != nil {
			p.Stop()
		}
	}
	h.pool.Close()
	h.nc.Close()
}

// scenario runs one check and records its outcome; it never aborts the run
// so the evidence shows every scenario.
func (h *harness) scenario(name, expected string, check func() (string, error)) bool {
	log.Printf("== %s", name)
	observed, err := check()
	r := result{Scenario: name, Expected: expected, Observed: observed, Passed: err == nil}
	if err != nil {
		r.Observed = strings.TrimSpace(observed + " FAILED: " + err.Error())
		log.Printf("FAIL %s: %s", name, r.Observed)
	} else {
		log.Printf("PASS %s: %s", name, observed)
	}
	h.report = append(h.report, r)
	return err == nil
}

func (h *harness) run(ctx context.Context) (failed bool) {
	var err error
	if h.engine, err = h.startEngine(ctx, nil); err != nil {
		h.engine.Stop()
		h.report = append(h.report, result{Scenario: "start", Expected: "engine ready", Observed: err.Error()})
		return true
	}
	if h.api, err = h.startAPI(ctx); err != nil {
		h.api.Stop()
		h.report = append(h.report, result{Scenario: "start", Expected: "api ready", Observed: err.Error()})
		return true
	}
	h.feed.start(ctx)
	checks := []struct {
		name, expected string
		check          func() (string, error)
	}{
		{"presets", "each preset and size has its own signals and cursor; an unknown size or preset returns 400 on REST and WS", func() (string, error) { return h.presets(ctx) }},
		{"concurrent snapshot and delta", "a client attaching during a busy feed sees its snapshot and then every change exactly once with contiguous cursors", func() (string, error) { return h.concurrentSnapshot(ctx) }},
		{"duplicates", "republishing an (episode_id, revision) is deduplicated by JetStream and changes neither PostgreSQL nor Redis", func() (string, error) { return h.duplicates(ctx) }},
		{"stale-signal fencing", "an older revision or an upsert after a withdrawal, replayed past deduplication, never resurrects a signal", func() (string, error) { return h.fencing(ctx) }},
		{"lost last notification", "a client that missed the last change converges on the REST snapshot cursor and state", func() (string, error) { return h.lostLast(ctx) }},
		{"crash before ack", "a consumer stopped after commit and before ack gets the message again; history and projection keep one record per key and no gap", func() (string, error) { return h.crashBeforeAck(ctx) }},
		{"redis restart", "the writer creates a new epoch, the refresh restores active signals, and clients receive a replacement snapshot", func() (string, error) { return h.redisRestart(ctx) }},
		{"broker outage", "with NATS stopped the served signals expire at expires_at_ms, history records a publish gap, and after the restart both consumers get past a lost delivery long before AckWait", func() (string, error) { return h.brokerOutage(ctx) }},
	}
	for _, c := range checks {
		if !h.scenario(c.name, c.expected, c.check) {
			failed = true
		}
	}
	return failed
}

func (h *harness) writeReport() error {
	revision, _ := exec.Command("git", "rev-parse", "HEAD").Output()
	out := map[string]any{
		"revision":  strings.TrimSpace(string(revision)),
		"run_at":    time.Now().UTC().Format(time.RFC3339),
		"topology":  h.env.topology,
		"scenarios": h.report,
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(h.env.evidence, "report.json"), append(data, '\n'), 0o644)
}

// compose runs one docker compose command against the harness stack.
func (h *harness) composeCmd(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, h.env.compose[0], append(h.env.compose[1:], args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("compose %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

// errFinal ends a wait at once: the condition can no longer become true.
var errFinal = errors.New("final")

func waitUntil(ctx context.Context, timeout time.Duration, cond func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		ok, err := cond()
		if ok {
			return nil
		}
		if errors.Is(err, errFinal) {
			return err
		}
		last = err
		select {
		case <-ctx.Done():
			if last != nil {
				return fmt.Errorf("timed out: %w", last)
			}
			return errors.New("timed out")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
