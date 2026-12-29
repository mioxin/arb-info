package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/loadprofile"
	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/qaproc"
	"github.com/mioxin/arb-info/internal/topology"
)

// settings are what qa/load/run.sh passes in the environment.
type settings struct {
	nats              qaproc.NATS
	redisURL          string
	engineDSN, apiDSN string
	notifierDSN       string
	bin               string // directory of the service binaries
	apiAddr, webURL   string
	chromium          string // empty: the browser that Playwright installed
	password          string // of every load account
	compose           []string
	archive           []string // environment of market-data
	minFreeBytes      int64
	disks             []string // a directory on each disk that the run can fill
	pinned            bool     // the system and the clients have threads of their own
}

func loadSettings() (settings, error) {
	var missing []string
	get := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	s := settings{
		redisURL:  get("REDIS_URL"),
		engineDSN: get("ENGINE_DSN"), apiDSN: get("API_DSN"), notifierDSN: get("NOTIFIER_DSN"),
		bin: get("LOAD_BIN"), apiAddr: get("LOAD_API_ADDR"), webURL: get("LOAD_WEB_URL"),
		chromium: os.Getenv("LOAD_CHROMIUM_PATH"), password: get("LOAD_PASSWORD"),
		compose: strings.Fields(get("QA_COMPOSE")), pinned: os.Getenv("LOAD_PINNED") == "1",
		disks: strings.Split(get("LOAD_DISKS"), "\n"),
	}
	for _, name := range []string{"ARCHIVE_S3_ENDPOINT", "ARCHIVE_S3_BUCKET", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		s.archive = append(s.archive, name+"="+get(name))
	}
	free, err := strconv.ParseInt(get("LOAD_MIN_FREE_GB"), 10, 64)
	if len(missing) > 0 {
		return s, fmt.Errorf("run it with qa/load/run.sh; not set: %s", strings.Join(missing, ", "))
	}
	if err != nil {
		return s, errors.New("LOAD_MIN_FREE_GB must be a whole number")
	}
	if s.nats, err = qaproc.LoadNATS(); err != nil {
		return s, err
	}
	s.minFreeBytes = free << 30
	return s, nil
}

// stand is the system under load. Its services run for the whole run, the
// feeds for one step.
type stand struct {
	settings
	profile  loadprofile.Profile
	evidence string

	nc       *nats.Conn
	js       jetstream.JetStream
	pool     *pgxpool.Pool
	services []*qaproc.Process
	feeds    []*qaproc.Process
}

func startStand(ctx context.Context, set settings, p loadprofile.Profile, evidence string) (_ *stand, err error) {
	s := &stand{settings: set, profile: p, evidence: evidence}
	defer func() {
		if err != nil {
			s.stop()
		}
	}()
	if s.nc, err = s.nats.Connect(ctx); err != nil {
		return nil, err
	}
	if s.js, err = jetstream.New(s.nc); err != nil {
		return nil, err
	}
	if s.pool, err = pgxpool.New(ctx, s.engineDSN); err != nil {
		return nil, err
	}

	// The topology and the partitions do not depend on the rate.
	files, err := p.Render(loadprofile.RunSteady, p.Ramp.Floor)
	if err != nil {
		return nil, err
	}
	config := filepath.Join(evidence, "config")
	if err := files.Write(config); err != nil {
		return nil, err
	}
	topologyFile := "TOPOLOGY_FILE=" + filepath.Join(config, "topology.json")
	start := func(name, bin string, env ...string) error {
		process, err := s.start(ctx, name, bin, env...)
		if process != nil {
			s.services = append(s.services, process)
		}
		return err
	}
	for i := range p.Engines {
		name := loadprofile.EngineName(i)
		if err := start(name, "arbitrage-engine", append(s.nats.Env(natsconn.Engine), "REDIS_URL="+s.redisURL, "POSTGRES_DSN="+s.engineDSN,
			topologyFile, "PARTITIONS_FILE="+filepath.Join(config, "partitions.json"), "ENGINE_INSTANCE="+name)...); err != nil {
			return nil, err
		}
	}
	// All clients share one address, so the limit of logins per address
	// must not hold them up.
	if err := start("api", "api", "HTTP_ADDR="+s.apiAddr, "REDIS_URL="+s.redisURL, "POSTGRES_DSN="+s.apiDSN, topologyFile,
		"API_TRUSTED_PROXIES=127.0.0.1/32", "API_RATE_AUTH_PER_MINUTE=600"); err != nil {
		return nil, err
	}
	// Without a bot token the notifier evaluates rules and sends nothing.
	if err := start("notifier", "notifier", append(s.nats.Env(natsconn.Notifier), "POSTGRES_DSN="+s.notifierDSN)...); err != nil {
		return nil, err
	}
	return s, nil
}

// start runs a service of the stand; its log is evidence.
func (s *stand) start(ctx context.Context, name, bin string, env ...string) (*qaproc.Process, error) {
	logFile, err := os.Create(s.logPath(name))
	if err != nil {
		return nil, err
	}
	return qaproc.Start(ctx, name, filepath.Join(s.bin, bin), env, logFile)
}

func (s *stand) logPath(name string) string { return filepath.Join(s.evidence, name+".log") }

// startFeeds runs one market-data process per venue with the rendered feeds.
func (s *stand) startFeeds(ctx context.Context, step, config string) error {
	for _, venue := range s.profile.Input.Venues {
		env := append(s.nats.Env(natsconn.MarketData), "MARKET_FEEDS="+filepath.Join(config, "feeds-"+venue+".json"))
		p, err := s.start(ctx, step+"-market-data-"+venue, "market-data", append(env, s.archive...)...)
		if p != nil {
			s.feeds = append(s.feeds, p)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *stand) stopFeeds() {
	for _, p := range s.feeds {
		p.Stop()
	}
	s.feeds = nil
}

func (s *stand) stop() {
	s.stopFeeds()
	for _, p := range slices.Backward(s.services) {
		p.Stop()
	}
	if s.pool != nil {
		s.pool.Close()
	}
	if s.nc != nil {
		s.nc.Close()
	}
}

// processes are the running services and feeds.
func (s *stand) processes() []*qaproc.Process { return slices.Concat(s.services, s.feeds) }

// register creates n members and one admin. The admin gets a shared alert
// rule for every view, so that the notifier has something to evaluate.
func (s *stand) register(ctx context.Context, n int, views []topology.View) ([]*account, error) {
	pool, err := pgxpool.New(ctx, s.apiDSN)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	svc := access.NewService(pool, access.Config{})
	var out []*account
	for i := range n + 1 {
		a := &account{name: fmt.Sprintf("load-%d", i+1), password: s.password}
		role := access.RoleMember
		if i == n {
			a.name, role = "load-admin", access.RoleAdmin
		}
		inv, err := svc.CreateInvitation(ctx, pgtype.UUID{}, role, nil, time.Hour)
		if err != nil {
			return nil, err
		}
		if _, err := svc.Register(ctx, inv.Token, a.name, a.password); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	admin := out[n]
	cl := &client{base: s.webURL, http: loopbackHTTP()}
	sess, err := cl.signIn(ctx, admin)
	if err != nil {
		return nil, err
	}
	for _, v := range views {
		if err := cl.addRule(ctx, sess, v); err != nil {
			return nil, err
		}
	}
	return out[:n], nil
}

// containerState is what docker knows about a container of the stand.
type containerState struct {
	service, startedAt string
	pid                int
	healthy            bool // running, and not killed for its memory
}

func (s *stand) containers(ctx context.Context) ([]containerState, error) {
	ids, err := s.composeOutput(ctx, "ps", "--quiet")
	if err != nil {
		return nil, err
	}
	out, err := output(ctx, "docker", append([]string{"inspect", "--format",
		`{{index .Config.Labels "com.docker.compose.service"}} {{.State.StartedAt}} {{.State.Pid}} {{and .State.Running (not .State.OOMKilled)}}`},
		strings.Fields(ids)...)...)
	if err != nil {
		return nil, fmt.Errorf("inspect the containers: %w", err)
	}
	var states []containerState
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 4 {
			return nil, fmt.Errorf("unexpected answer of docker inspect: %q", line)
		}
		pid, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, err
		}
		states = append(states, containerState{service: f[0], startedAt: f[1], pid: pid, healthy: f[3] == "true"})
	}
	return states, nil
}

func (s *stand) composeOutput(ctx context.Context, args ...string) (string, error) {
	out, err := output(ctx, s.compose[0], slices.Concat(s.compose[1:], args)...)
	if err != nil {
		// The arguments of the exec error could hold the environment.
		return "", fmt.Errorf("docker compose %s failed", args[0])
	}
	return out, nil
}

// waitDrained waits until every consumer has handled the whole stream.
func (s *stand) waitDrained(ctx context.Context, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for ctx.Err() == nil {
		waiting := uint64(0)
		for _, name := range consumerNames {
			c, err := s.consumer(ctx, name)
			if err != nil {
				return err
			}
			waiting = max(waiting, c.pending)
		}
		if waiting == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the consumers did not catch up within %v: %d messages wait", limit, waiting)
		}
		pause(ctx, time.Second)
	}
	return ctx.Err()
}

// checkDisk stops a run before it fills a disk.
func (s *stand) checkDisk() error {
	for _, dir := range s.disks {
		var fs syscall.Statfs_t
		if err := syscall.Statfs(dir, &fs); err != nil {
			return fmt.Errorf("read the free disk space: %w", err)
		}
		if free := int64(fs.Bavail) * int64(fs.Bsize); free < s.minFreeBytes {
			return fmt.Errorf("only %d GB of a disk are free, the limit is %d GB: the run stops", free>>30, s.minFreeBytes>>30)
		}
	}
	return nil
}

// alive reports the first service that has ended.
func (s *stand) alive() error {
	for _, p := range s.processes() {
		if err, ended := p.Exited(0); ended {
			return fmt.Errorf("%s ended during the run (%v); see its log", p.Name, err)
		}
	}
	return nil
}
