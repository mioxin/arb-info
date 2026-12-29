// Command replay-verify is the stage 7 acceptance harness. It runs the real
// market-data (synthetic feeds, 5 s segments, control data) and
// arbitrage-engine binaries, stops and restarts the object store while they
// work, then checks the replay, retention and metric scenarios of
// docs/decisions/archive.md against the archive and the feeds' independent
// control data. Every scenario writes its expected and observed result to
// the evidence directory; the command exits non-zero when any fails.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/qaproc"
)

type env struct {
	nats                              qaproc.NATS
	postgresDSN, redisURL             string
	marketBin, engineBin, feeds, topo string
	metricsURL, evidence              string
	compose                           []string
	s3                                archive.S3Config
}

func loadEnv() (env, error) {
	e := env{
		postgresDSN: os.Getenv("POSTGRES_DSN"), redisURL: os.Getenv("REDIS_URL"),
		marketBin: os.Getenv("MARKET_DATA_BIN"), engineBin: os.Getenv("ENGINE_BIN"),
		feeds: os.Getenv("MARKET_FEEDS"), topo: os.Getenv("TOPOLOGY_FILE"),
		metricsURL: os.Getenv("METRICS_URL"), evidence: os.Getenv("EVIDENCE_DIR"),
		compose: strings.Fields(os.Getenv("QA_COMPOSE")),
		s3: archive.S3Config{
			Endpoint: os.Getenv("ARCHIVE_S3_ENDPOINT"), Region: os.Getenv("AWS_REGION"), Bucket: os.Getenv("ARCHIVE_S3_BUCKET"),
		},
	}
	for name, v := range map[string]string{
		"POSTGRES_DSN": e.postgresDSN, "REDIS_URL": e.redisURL,
		"MARKET_DATA_BIN": e.marketBin, "ENGINE_BIN": e.engineBin, "MARKET_FEEDS": e.feeds,
		"TOPOLOGY_FILE": e.topo, "METRICS_URL": e.metricsURL, "EVIDENCE_DIR": e.evidence,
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
	store  *archive.S3Store
	report []result
}

func (h *harness) record(scenario, expected, observed string, passed bool) {
	status := "PASS"
	if !passed {
		status = "FAIL"
	}
	log.Printf("%s %s: %s", status, scenario, observed)
	h.report = append(h.report, result{scenario, expected, observed, passed})
}

// segmentSeconds is the archive segment length of the run; reconnects in
// the feeds last longer, so a syncing book always crosses a rotation.
const segmentSeconds = 5

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	e, err := loadEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	store, err := archive.NewS3StoreFromConfig(ctx, e.s3)
	if err != nil {
		log.Fatal(err)
	}
	h := &harness{env: e, store: store}
	err = h.run(ctx)
	raw, _ := json.MarshalIndent(h.report, "", "  ")
	if werr := os.WriteFile(filepath.Join(e.evidence, "scenarios.json"), raw, 0o644); werr != nil {
		log.Print(werr)
	}
	failed := 0
	for _, r := range h.report {
		if !r.Passed {
			failed++
		}
	}
	if err != nil {
		log.Fatalf("harness error: %v", err)
	}
	if failed > 0 || len(h.report) == 0 {
		log.Fatalf("%d of %d scenarios failed", failed, len(h.report))
	}
	log.Printf("all %d scenarios passed", len(h.report))
}

func (h *harness) run(ctx context.Context) error {
	controlDir := filepath.Join(h.env.evidence, "control")
	if err := os.MkdirAll(controlDir, 0o755); err != nil {
		return err
	}
	nc, err := h.env.nats.Connect(ctx)
	if err != nil {
		return err
	}
	defer nc.Close()
	var states atomic.Int64
	sub, err := nc.Subscribe("book.state.v1.*", func(*nats.Msg) { states.Add(1) })
	if err != nil {
		return err
	}
	defer sub.Unsubscribe()

	engine, err := spawn(ctx, h.env.evidence, "arbitrage-engine", h.env.engineBin, append(h.env.nats.Env(natsconn.Engine),
		"POSTGRES_DSN="+h.env.postgresDSN, "REDIS_URL="+h.env.redisURL, "TOPOLOGY_FILE="+h.env.topo))
	defer func() { engine.stop() }()
	if err != nil {
		return err
	}
	md, err := spawn(ctx, h.env.evidence, "market-data", h.env.marketBin, append(h.env.nats.Env(natsconn.MarketData),
		"MARKET_FEEDS="+h.env.feeds,
		"ARCHIVE_S3_ENDPOINT="+h.env.s3.Endpoint, "ARCHIVE_S3_BUCKET="+h.env.s3.Bucket,
		"AWS_REGION="+h.env.s3.Region,
		"AWS_ACCESS_KEY_ID="+os.Getenv("AWS_ACCESS_KEY_ID"), "AWS_SECRET_ACCESS_KEY="+os.Getenv("AWS_SECRET_ACCESS_KEY"),
		"METRICS_URL="+h.env.metricsURL, fmt.Sprintf("ARCHIVE_SEGMENT_SECONDS=%d", segmentSeconds),
		"SYNTHETIC_CONTROL_DIR="+controlDir,
	))
	defer func() { md.stop() }()
	if err != nil {
		return err
	}
	runStart := time.Now().UnixMilli()

	log.Print("phase 1: archive healthy (40 s)")
	time.Sleep(40 * time.Second)

	log.Print("phase 2: object store stopped (25 s)")
	// The store refuses uploads from the start of the stop, which can take
	// 10 s, so an outage begins before the command and not after it.
	outageStart := time.Now().UnixMilli()
	if err := h.compose("stop", "s3"); err != nil {
		return err
	}
	before := states.Load()
	time.Sleep(25 * time.Second)
	h.outageWhileWorking(md, engine, states.Load()-before)
	if err := h.compose("start", "s3"); err != nil {
		return err
	}
	outageEnd := time.Now().UnixMilli()

	log.Print("phase 3: archive recovered (45 s)")
	time.Sleep(45 * time.Second)

	log.Print("phase 4: SIGTERM with the object store down")
	finalOutage := time.Now().UnixMilli()
	if err := h.compose("stop", "s3"); err != nil {
		return err
	}
	time.Sleep(3 * time.Second)
	runEnd := time.Now().UnixMilli()
	exitErr, took := md.stop()
	h.record("9c shutdown with the archive down",
		"SIGTERM while S3 is down: market-data exits 0 within the 7 s Compose grace, recording the unwritten segment as incomplete",
		fmt.Sprintf("exit error=%v after %s", exitErr, took.Round(10*time.Millisecond)),
		exitErr == nil && took < 7*time.Second)
	engine.stop()
	if err := h.compose("start", "s3"); err != nil {
		return err
	}
	if err := h.waitStore(ctx); err != nil {
		return err
	}

	c := &checker{h: h, ctx: ctx, controlDir: controlDir, runStart: runStart, runEnd: runEnd,
		outages: []archive.Interval{{FromMS: outageStart, ToMS: outageEnd}, {FromMS: finalOutage, ToMS: runEnd + 1000}}}
	return c.all()
}

// outageWhileWorking is scenario 9's live half: with S3 down, the collector
// stays ready, book states keep flowing, the engine stays ready, and the
// archive status reports the failure.
func (h *harness) outageWhileWorking(md, engine *process, statesDuring int64) {
	mdReady := md.status("/ready") == http.StatusOK
	engineReady := engine.status("/ready") == http.StatusOK
	var st struct {
		Markets []archive.Status `json:"markets"`
	}
	failing := 0
	if err := md.getJSON("/v1/archive/status", &st); err == nil {
		for _, m := range st.Markets {
			if m.LastError != "" && (m.Failed > 0 || m.Dropped > 0) && len(m.RecentIncomplete) > 0 {
				failing++
			}
		}
	}
	h.record("9a archive failure while the engine works",
		"S3 down 25 s: market-data /ready 200, book states flowing, engine /ready 200, status shows failure and incomplete interval for every market",
		fmt.Sprintf("market-data ready=%v, states during outage=%d, engine ready=%v, markets reporting failure=%d/%d",
			mdReady, statesDuring, engineReady, failing, len(st.Markets)),
		mdReady && engineReady && statesDuring > 100 && failing == len(st.Markets) && failing > 0)
}

func (h *harness) compose(args ...string) error {
	cmd := exec.Command(h.env.compose[0], append(h.env.compose[1:], args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %v: %s", args, err, out)
	}
	return nil
}

// process is one service binary run by the harness.
type process struct {
	name string
	base string
	cmd  *exec.Cmd
	done chan error
}

func spawn(ctx context.Context, evidence, name, bin string, extra []string) (*process, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := l.Addr().String()
	l.Close()
	logFile, err := os.Create(filepath.Join(evidence, name+".log"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HTTP_ADDR=" + addr}, extra...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, err
	}
	p := &process{name: name, base: "http://" + addr, cmd: cmd, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait(); logFile.Close() }()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-p.done:
			p.done <- err
			return p, fmt.Errorf("%s exited: %v", name, err)
		case <-ctx.Done():
			return p, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if p.status("/ready") == http.StatusOK {
			return p, nil
		}
	}
	return p, fmt.Errorf("%s not ready in 60 s", name)
}

func (p *process) status(path string) int {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(p.base + path)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (p *process) getJSON(path string, v any) error {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(p.base + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

// stop sends SIGTERM and returns the exit error and how long the process
// took to exit; it kills the process after 15 s.
func (p *process) stop() (error, time.Duration) {
	if p == nil {
		return nil, 0
	}
	select {
	case err := <-p.done:
		p.done <- err
		return err, 0
	default:
	}
	start := time.Now()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-p.done:
		p.done <- err
		return err, time.Since(start)
	case <-time.After(15 * time.Second):
		_ = p.cmd.Process.Kill()
		err := <-p.done
		p.done <- err
		return errors.New("killed after 15 s"), time.Since(start)
	}
}

// waitStore waits until the restarted object store answers listings.
func (h *harness) waitStore(ctx context.Context) error {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := h.store.List(ctx, "l2/"); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("object store did not come back")
}
