// Command coverage-verify is the stage 8 acceptance harness (make
// qa-coverage). It runs four synthetic market-data processes (one per
// venue, ten assets each), two partitioned engines (engine-a also hosts the
// history and projection consumers) and two API replicas against NATS,
// PostgreSQL, Redis and an object store, and checks the coverage and
// handover scenarios of docs/decisions/partitions.md. Every scenario writes
// its expected and observed result to the evidence directory; the command
// exits non-zero when any scenario fails.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"

	"github.com/mioxin/arb-info/internal/partition"
	"github.com/mioxin/arb-info/internal/projection"
	"github.com/mioxin/arb-info/internal/qaproc"
	"github.com/mioxin/arb-info/internal/signals"
	"github.com/mioxin/arb-info/internal/topology"
)

// The scenario layout, checked against the partitions file at start.
const (
	engineA = "engine-a" // consumer host and owner of moved and ghost
	engineB = "engine-b"
	// moved is handed from engine-a, which publishes its mutations late
	// (QA_DELAY_PARTITION), to engine-b in the reordered handover.
	moved      = "synthetic_ETH"
	movedDelay = 4 * time.Second
	// zombied is handed from engine-b, cut off from PostgreSQL, to
	// engine-a before Redis restarts.
	zombied = "synthetic_DOGE"
	// ghost is in the topology on binance and okx; only binance feeds it.
	ghost = "synthetic_GHOST"
	// grace is OWNERSHIP_GRACE of both engines.
	grace = 15 * time.Second
	// ackWait is CONSUMER_ACK_WAIT; a third of it bounds one attempt.
	ackWait = 3 * time.Second
)

type env struct {
	natsURL, redisURL             string
	engineDSN, engineBDSN, apiDSN string
	operatorDSN, adminDSN         string
	engineBin, apiBin, marketBin  string
	ctlBin, coverageDir, evidence string
	compose                       []string
	topologyFile, partitionsFile  string
	feedsFiles                    []string
	archive                       []string // passed through to market-data
}

func loadEnv() (env, error) {
	e := env{
		natsURL:     os.Getenv("NATS_URL"),
		redisURL:    os.Getenv("REDIS_URL"),
		engineDSN:   os.Getenv("ENGINE_DSN"),
		apiDSN:      os.Getenv("API_DSN"),
		operatorDSN: os.Getenv("OPERATOR_DSN"),
		engineBDSN:  os.Getenv("ENGINE_B_POSTGRES_DSN"),
		adminDSN:    os.Getenv("POSTGRES_ADMIN_DSN"),
		engineBin:   os.Getenv("ENGINE_BIN"),
		apiBin:      os.Getenv("API_BIN"),
		marketBin:   os.Getenv("MARKET_DATA_BIN"),
		ctlBin:      os.Getenv("PARTITIONCTL_BIN"),
		coverageDir: os.Getenv("COVERAGE_DIR"),
		evidence:    os.Getenv("EVIDENCE_DIR"),
		compose:     strings.Fields(os.Getenv("QA_COMPOSE")),
	}
	for name, v := range map[string]string{
		"NATS_URL": e.natsURL, "REDIS_URL": e.redisURL, "ENGINE_DSN": e.engineDSN,
		"API_DSN": e.apiDSN, "OPERATOR_DSN": e.operatorDSN,
		"ENGINE_B_POSTGRES_DSN": e.engineBDSN, "POSTGRES_ADMIN_DSN": e.adminDSN,
		"ENGINE_BIN": e.engineBin, "API_BIN": e.apiBin, "MARKET_DATA_BIN": e.marketBin,
		"PARTITIONCTL_BIN": e.ctlBin, "COVERAGE_DIR": e.coverageDir, "EVIDENCE_DIR": e.evidence,
	} {
		if v == "" {
			return e, fmt.Errorf("%s is required", name)
		}
	}
	if len(e.compose) == 0 {
		return e, errors.New("QA_COMPOSE is required")
	}
	for _, name := range []string{"ARCHIVE_S3_ENDPOINT", "ARCHIVE_S3_BUCKET", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		v := os.Getenv(name)
		if v == "" {
			return e, fmt.Errorf("%s is required", name)
		}
		e.archive = append(e.archive, name+"="+v)
	}
	e.topologyFile = filepath.Join(e.coverageDir, "topology.json")
	e.partitionsFile = filepath.Join(e.coverageDir, "partitions.json")
	var err error
	if e.feedsFiles, err = filepath.Glob(filepath.Join(e.coverageDir, "feeds-*.json")); err != nil || len(e.feedsFiles) == 0 {
		return e, fmt.Errorf("no feeds files in %s (%v)", e.coverageDir, err)
	}
	return e, nil
}

// result is one scenario's evidence record.
type result struct {
	Scenario string `json:"scenario"`
	Expected string `json:"expected"`
	Observed string `json:"observed"`
	Passed   bool   `json:"passed"`
}

type harness struct {
	env      env
	topo     topology.Config
	owners   map[string]string // partition -> instance, from the file
	nc       *nats.Conn
	natsErrs natsErrors // asynchronous client errors (slow consumer)
	js       jetstream.JetStream
	pool     *pgxpool.Pool // arb_app, the role of engine-a
	admin    *pgxpool.Pool // superuser, for the role revocation
	rdb      *redis.Client
	store    *projection.Redis
	key      string // the API read key

	bus     *busObserver
	log     *logTail
	backlog *backlogSampler

	markets map[string]*qaproc.Process // venue -> market-data
	engines map[string]*qaproc.Process // instance -> engine process
	apis    []*qaproc.Process

	// healthy are the observation windows of scenario 7, recorded by the
	// handover scenarios; stale is scenario 2's evidence for scenario 4.
	healthy []window
	stale   staleEvidence

	report []result
	extra  map[string]any // capacity evidence
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	e, err := loadEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	h, err := newHarness(ctx, e)
	if err != nil {
		log.Fatal(err)
	}
	started := time.Now()
	failed := h.run(ctx)
	h.close()
	h.extra["run_seconds"] = time.Since(started).Seconds()
	if err := h.writeReport(); err != nil {
		log.Fatal(err)
	}
	if failed {
		os.Exit(1)
	}
}

func newHarness(ctx context.Context, e env) (*harness, error) {
	topo, err := topology.Load(e.topologyFile)
	if err != nil {
		return nil, err
	}
	file, err := partition.LoadFile(e.partitionsFile)
	if err != nil {
		return nil, err
	}
	owners, err := file.Owners()
	if err != nil {
		return nil, err
	}
	for p, want := range map[string]string{moved: engineA, ghost: engineA, zombied: engineB, partition.Consumers: engineA} {
		if owners[p] != want {
			return nil, fmt.Errorf("partitions file: %s must belong to %s, not %q", p, want, owners[p])
		}
	}
	h := &harness{
		env: e, topo: topo, owners: owners,
		markets: map[string]*qaproc.Process{}, engines: map[string]*qaproc.Process{}, extra: map[string]any{},
	}
	if h.nc, err = nats.Connect(e.natsURL, nats.Name("coverage-verify"), nats.MaxReconnects(-1), nats.ErrorHandler(h.natsErrs.record)); err != nil {
		return nil, err
	}
	if h.js, err = jetstream.New(h.nc); err != nil {
		return nil, err
	}
	if h.pool, err = pgxpool.New(ctx, e.engineDSN); err != nil {
		return nil, err
	}
	if h.admin, err = pgxpool.New(ctx, e.adminDSN); err != nil {
		return nil, err
	}
	ropts, err := redis.ParseURL(e.redisURL)
	if err != nil {
		return nil, errors.New("invalid REDIS_URL")
	}
	h.rdb = redis.NewClient(ropts)
	// The harness only reads the store; the bounds are those of the engine.
	if h.store, err = projection.NewRedis(h.rdb, projection.RedisConfig{
		FenceTTL: 2 * signals.DefaultStreamConfig().MaxAge, LogLength: 10_000,
	}); err != nil {
		return nil, err
	}
	if h.key, err = seedReader(ctx, e.apiDSN); err != nil {
		return nil, fmt.Errorf("seed API reader: %w", err)
	}
	return h, nil
}

func (h *harness) close() {
	for _, p := range h.apis {
		p.Stop()
	}
	for _, p := range h.engines {
		p.Stop()
	}
	for _, p := range h.markets {
		p.Stop()
	}
	h.bus.stop()
	h.log.stop()
	h.backlog.stop()
	h.rdb.Close()
	h.admin.Close()
	h.pool.Close()
	h.nc.Close()
}

// scenario runs one check and records its outcome; it never aborts the run
// so the evidence shows every scenario.
func (h *harness) scenario(name, expected string, check func() (string, error)) bool {
	log.Printf("== %s", name)
	started := time.Now()
	observed, err := guarded(check)
	r := result{Scenario: name, Expected: expected, Observed: observed, Passed: err == nil}
	if err != nil {
		r.Observed = strings.TrimSpace(observed + " FAILED: " + err.Error())
		log.Printf("FAIL %s (%s): %s", name, time.Since(started).Round(time.Second), r.Observed)
	} else {
		log.Printf("PASS %s (%s): %s", name, time.Since(started).Round(time.Second), observed)
	}
	h.report = append(h.report, r)
	return err == nil
}

// guarded turns a panic of a check into its failure, so the harness still
// stops every process it started and writes the report.
func guarded(check func() (string, error)) (observed string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return check()
}

func (h *harness) run(ctx context.Context) (failed bool) {
	if err := h.start(ctx); err != nil {
		h.report = append(h.report, result{Scenario: "start", Expected: "every process ready", Observed: err.Error()})
		return true
	}
	checks := []struct {
		name, expected string
		check          func(context.Context) (string, error)
	}{
		{"1 coverage", "every fed market (40 plus the ghost's binance leg) is ready; every format recovers from a reconnect and a gap; all 60 venue pairs of the 10 assets get a signal", h.coverage},
		{"8 api replicas", "each replica's REST snapshot equals the other replica's stream state at the same epoch and cursor", h.apiReplicas},
		{"5a reordered handover", "engine-a's late messages for the moved partition land after engine-b's first mutation and are fenced: no engine-a episode is active in Redis or either API after the marker, history equals Redis, the close rows equal the withdraw log entries, history fenced a message after the raise", h.reorderedHandover},
		{"9 ownership store lost", "engine-b without PostgreSQL keeps reaching Redis through engine-a's consumers for under the grace, then self-fences and publishes nothing; after the restore it re-claims with higher epochs", h.storeLost},
		{"5b zombie and Redis restart", "after handing engine-b's partition to engine-a and restarting Redis once both APIs serve the raise, no engine-b-epoch episode of it appears under the new projection epoch in the Redis log or either API; engine-a's signals return; engine-b stops within the grace and re-claims the rest after the restore; history equals Redis", h.zombieRedisRestart},
		{"10a same-name engine-b", "a second engine-b takes every row; the first releases within 2 s; no epoch is published by both", h.sameNameEngine},
		{"10b same-name consumer host", "a second engine-a takes the consumer role only after the first released it, no stream rewind log, no new stream gap row, contiguous view cursors", h.sameNameConsumerHost},
		{"7 healthy partitions continue", "partitions not moved and served by an engine with its store get an upsert in every 3 s window during the handover scenarios", h.healthyPartitions},
		{"2 two venues down", "stopping binance and bybit withdraws every episode involving them within max_age + sweep; the okx/bitget pair keeps getting revisions", h.twoVenuesDown},
		{"3 three venues down", "stopping okx too leaves no active signal for any asset", h.threeVenuesDown},
		{"4 missing and expired books", "a market without a feed never produces an episode; books gone silent end in stale_book withdrawals", h.missingAndExpired},
		{"11 consumer capacity", "the projection backlog exceeds 100 for no longer than 10 s; rates, raises and the backlog curve are recorded", h.capacity},
		{"observer complete", "the harness's bus subscriptions dropped no message, so every check above saw the whole bus", h.observerComplete},
	}
	for _, c := range checks {
		if !h.scenario(c.name, c.expected, func() (string, error) { return c.check(ctx) }) {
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
		"scenarios": h.report,
		"evidence":  h.extra,
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(h.env.evidence, "report.json"), append(data, '\n'), 0o644)
}

// errFinal ends a wait at once: the condition can no longer become true.
var errFinal = errors.New("final")

// waitUntil polls cond every 100 ms until it holds, it fails finally, or
// timeout passes.
func waitUntil(ctx context.Context, timeout time.Duration, cond func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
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
		case <-t.C:
		}
	}
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
