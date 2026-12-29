// Command access-verify is the stage 9 acceptance harness (make qa-access).
// It runs the real engine, two API replicas on one database and the
// accessctl command, checks registration, replay, ownership, expiry,
// cross-replica revocation, rate limits, CSRF and fail-closed streams, and
// finally searches every artifact of the run for the secrets it issued.
//
// The harness keeps the run's secrets in memory only; evidence records
// their SHA-256 prefixes.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/qaproc"
)

type env struct {
	engineDSN, apiDSN, adminDSN     string
	nats                            qaproc.NATS
	redisURL                        string
	engineBin, apiBin, accessctlBin string
	topology, evidence              string
	compose                         []string
}

func loadEnv() (env, error) {
	e := env{
		engineDSN: os.Getenv("ENGINE_DSN"), apiDSN: os.Getenv("API_DSN"), adminDSN: os.Getenv("POSTGRES_ADMIN_DSN"),
		redisURL:  os.Getenv("REDIS_URL"),
		engineBin: os.Getenv("ENGINE_BIN"), apiBin: os.Getenv("API_BIN"), accessctlBin: os.Getenv("ACCESSCTL_BIN"),
		topology: os.Getenv("TOPOLOGY_FILE"), evidence: os.Getenv("EVIDENCE_DIR"),
		compose: strings.Fields(os.Getenv("QA_COMPOSE")),
	}
	for name, v := range map[string]string{
		"ENGINE_DSN": e.engineDSN, "API_DSN": e.apiDSN, "POSTGRES_ADMIN_DSN": e.adminDSN, "REDIS_URL": e.redisURL,
		"ENGINE_BIN": e.engineBin, "API_BIN": e.apiBin, "ACCESSCTL_BIN": e.accessctlBin,
		"TOPOLOGY_FILE": e.topology, "EVIDENCE_DIR": e.evidence, "QA_COMPOSE": os.Getenv("QA_COMPOSE"),
	} {
		if v == "" {
			return env{}, fmt.Errorf("%s is required", name)
		}
	}
	var err error
	e.nats, err = qaproc.LoadNATS()
	return e, err
}

type result struct {
	Name     string `json:"name"`
	Expected string `json:"expected"`
	Observed string `json:"observed"`
	Pass     bool   `json:"pass"`
}

type harness struct {
	env    env
	admin  *pgxpool.Pool // superuser, for clock and out-of-band changes
	engine *process
	api    [2]*process
	report []result

	mu      sync.Mutex
	secrets []string
	nextIP  int

	adminCookie string
}

// logBuf keeps the harness's own output for the leak scan.
var logBuf syncBuffer

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	log.SetOutput(io.MultiWriter(os.Stdout, &logBuf))
	e, err := loadEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	h := &harness{env: e}
	ok := h.run(ctx)
	h.close()
	if !ok {
		os.Exit(1)
	}
}

func (h *harness) run(ctx context.Context) bool {
	var err error
	if h.admin, err = pgxpool.New(ctx, h.env.adminDSN); err != nil {
		log.Printf("FAIL setup: %v", err)
		return false
	}
	if err := h.start(ctx); err != nil {
		log.Printf("FAIL setup: %v", err)
		return false
	}
	if err := h.bootstrap(ctx); err != nil {
		log.Printf("FAIL bootstrap: %v", err)
		return false
	}
	h.scenarios(ctx)
	// Stop the services first, so their logs are complete for the scan.
	h.stopServices()
	h.scenario("9 secret leakage",
		"no issued password, invitation, session token, key or Telegram binding token appears in service, database or harness logs or evidence",
		func() (string, error) { return h.leakScan(ctx) })
	return h.writeReport()
}

func (h *harness) start(ctx context.Context) error {
	var err error
	if h.engine, err = h.spawn(ctx, "arbitrage-engine", h.env.engineBin,
		append(h.env.nats.Env(natsconn.Engine), "POSTGRES_DSN="+h.env.engineDSN)); err != nil {
		return err
	}
	for i := range h.api {
		if h.api[i], err = h.spawn(ctx, fmt.Sprintf("api-%d", i+1), h.env.apiBin, []string{
			"POSTGRES_DSN=" + h.env.apiDSN,
			// The harness is the trusted proxy: it names each client in
			// X-Forwarded-For.
			"API_TRUSTED_PROXIES=127.0.0.1/32",
			"API_INSECURE_COOKIES=1",
			fmt.Sprintf("API_RATE_AUTH_PER_MINUTE=%d", authPerMinute),
			"TELEGRAM_BOT_USERNAME=" + botUsername,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (h *harness) stopServices() {
	for _, p := range append([]*process{h.engine}, h.api[:]...) {
		p.stop()
	}
}

func (h *harness) close() {
	h.stopServices()
	if h.admin != nil {
		h.admin.Close()
	}
}

// scenario runs one check and records its outcome; it never aborts the run
// so the evidence shows every scenario.
func (h *harness) scenario(name, expected string, check func() (string, error)) {
	log.Printf("== %s", name)
	observed, err := check()
	r := result{Name: name, Expected: expected, Observed: observed, Pass: err == nil}
	if err != nil {
		r.Observed = strings.TrimSpace(observed + " ERROR: " + err.Error())
		log.Printf("FAIL %s: %s", name, r.Observed)
	} else {
		log.Printf("PASS %s: %s", name, observed)
	}
	h.report = append(h.report, r)
}

func (h *harness) writeReport() bool {
	ok := true
	for _, r := range h.report {
		ok = ok && r.Pass
	}
	b, _ := json.MarshalIndent(h.report, "", "  ")
	_ = os.WriteFile(filepath.Join(h.env.evidence, "report.json"), b, 0o644)
	passed := 0
	for _, r := range h.report {
		if r.Pass {
			passed++
		}
	}
	log.Printf("%d/%d scenarios passed", passed, len(h.report))
	return ok && len(h.report) > 0
}

// secret remembers an issued secret for the leak scan and returns it.
func (h *harness) secret(s string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.secrets = append(h.secrets, s)
	return s
}

// fingerprint is how evidence refers to a secret.
func fingerprint(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

// clientIP returns a fresh documentation-range address, so each logical
// client has its own rate-limit bucket.
func (h *harness) clientIP() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextIP++
	return fmt.Sprintf("198.51.%d.%d", 100+h.nextIP/250, 1+h.nextIP%250)
}

// --- processes

type process struct {
	name string
	base string
	cmd  *exec.Cmd
	done chan error
}

func (h *harness) spawn(ctx context.Context, name, bin string, extra []string) (*process, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := l.Addr().String()
	l.Close()
	logFile, err := os.Create(filepath.Join(h.env.evidence, name+".log"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin)
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HTTP_ADDR=" + addr,
		"TOPOLOGY_FILE=" + h.env.topology, "REDIS_URL=" + h.env.redisURL,
	}, extra...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, err
	}
	p := &process{name: name, base: "http://" + addr, cmd: cmd, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait(); logFile.Close() }()
	deadline := time.Now().Add(60 * time.Second)
	for {
		select {
		case err := <-p.done:
			p.done <- err
			return nil, fmt.Errorf("%s exited: %v", name, err)
		default:
		}
		if resp, err := http.Get(p.base + "/ready"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p, nil
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			p.stop()
			return nil, fmt.Errorf("%s not ready", name)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (p *process) stop() {
	if p == nil {
		return
	}
	select {
	case err := <-p.done:
		p.done <- err
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-p.done:
		p.done <- err
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
	}
}

// --- leak scan

func (h *harness) leakScan(ctx context.Context) (string, error) {
	stack := filepath.Join(h.env.evidence, "stack.log")
	out, err := exec.CommandContext(ctx, h.env.compose[0], append(h.env.compose[1:], "logs", "--no-color")...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("collect stack logs: %v", err)
	}
	if err := os.WriteFile(stack, out, 0o644); err != nil {
		return "", err
	}
	h.mu.Lock()
	secrets := append([]string(nil), h.secrets...)
	h.mu.Unlock()
	if len(secrets) < 10 {
		return "", fmt.Errorf("only %d secrets were tracked", len(secrets))
	}
	sources := map[string]string{"harness output": logBuf.String()}
	files := 0
	err = filepath.WalkDir(h.env.evidence, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		sources[filepath.Base(path)] = string(b)
		return nil
	})
	if err != nil {
		return "", err
	}
	var leaks []string
	for src, text := range sources {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				leaks = append(leaks, fmt.Sprintf("%s contains secret %s", src, fingerprint(s)))
			}
		}
		for _, prefix := range []string{"arbi_", "arbs_", "arbk_", "arbt_"} {
			if containsToken(text, prefix) {
				leaks = append(leaks, fmt.Sprintf("%s contains a %s token", src, prefix))
			}
		}
	}
	observed := fmt.Sprintf("%d secrets searched in %d files and the harness output", len(secrets), files)
	if len(leaks) > 0 {
		return observed, errors.New(strings.Join(leaks, "; "))
	}
	return observed + "; none found", nil
}

// containsToken reports whether text holds a full-length token of a kind.
func containsToken(text, prefix string) bool {
	for i := strings.Index(text, prefix); i >= 0; {
		if tokenAt(text[i:]) {
			return true
		}
		next := strings.Index(text[i+1:], prefix)
		if next < 0 {
			return false
		}
		i += 1 + next
	}
	return false
}

// tokenAt reports whether s starts with a full-length token.
func tokenAt(s string) bool {
	const n = 5 + 43
	if len(s) < n {
		return false
	}
	for _, c := range s[5:n] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
