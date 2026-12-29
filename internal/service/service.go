// Package service runs the baseline HTTP lifecycle for each backend command.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const probeTimeout = time.Second

// appPrefix is the public surface; everything else is for operators.
const appPrefix = "/v1/"

var client = &http.Client{
	Timeout: probeTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// App is the domain part of a command. Routes are served under /v1/ next
// to /health and /ready, Status, an operator view of the process, at
// GET /status outside the public /v1/ surface, Ready adds a readiness
// condition, Metrics are the App's collectors for GET /metrics, also
// outside the public surface, Run is the background work (when it returns,
// the service shuts down), and Close releases the App's resources after
// shutdown.
type App struct {
	Routes http.Handler
	Status http.Handler
	Ready  func() bool
	// Metrics are read at every scrape, so they must answer quickly.
	Metrics []prometheus.Collector
	Run     func(ctx context.Context) error
	Close   func()
}

// Builder creates the App once the dependency checks are configured.
type Builder func(ctx context.Context) (App, error)

// Main runs a command that only serves health and readiness.
func Main(name string) { MainApp(name, nil) }

// MainApp runs a command with its domain App.
func MainApp(name string, build Builder) {
	if err := run(name, build); err != nil {
		slog.Error("service failed", "service", name, "error", err)
		os.Exit(1)
	}
}

func run(name string, build Builder) (err error) {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || (os.Args[1] != "health" && os.Args[1] != "ready") {
			return errors.New("usage: service [health|ready]")
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("invalid HTTP_ADDR: %w", err)
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "localhost"
		}
		return probe(context.Background(), "http://"+net.JoinHostPort(host, port)+"/"+os.Args[1], client)
	}
	expected, err := expectedProcesses(os.Getenv("EXPECTED_PROCESSES"))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if pprofAddr := os.Getenv("PPROF_ADDR"); pprofAddr != "" {
		listener, err := listenPprof(pprofAddr)
		if err != nil {
			return err
		}
		profiles := pprofServer()
		defer profiles.Close()
		slog.Warn("profiling is on", "service", name, "address", listener.Addr())
		go func() {
			if err := profiles.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				slog.Error("profiling stopped", "error", err)
			}
		}()
	}
	deps, err := configuredDependencies(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := deps.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	var app App
	if build != nil {
		if app, err = build(ctx); err != nil {
			return err
		}
		if app.Close != nil {
			defer app.Close()
		}
	}
	if app.Ready != nil {
		deps.check("application", func(context.Context) error {
			if !app.Ready() {
				return errors.New("application not ready")
			}
			return nil
		})
	}

	requests := newRequestDuration()
	metrics, err := metricsHandler(append(app.Metrics, requests, deps.up, expected)...)
	if err != nil {
		return err
	}
	if app.Routes != nil {
		app.Routes = instrument(requests, app.Routes)
	}

	readiness := newReadinessDrain()
	defer readiness.begin()
	server := &http.Server{
		Addr:              addr,
		Handler:           withEndpoint(withEndpoint(routes(readiness, deps, app.Routes), "/status", app.Status), "/metrics", metrics),
		ReadHeaderTimeout: 3 * time.Second,
		WriteTimeout:      3 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	slog.Info("listening", "service", name, "address", listener.Addr())
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	appCtx, cancelApp := context.WithCancel(ctx)
	defer cancelApp()
	appDone := make(chan error, 1)
	if app.Run != nil {
		go func() { appDone <- app.Run(appCtx) }()
	}
	appRunning := app.Run != nil
	var appErr error
	// stopApp cancels the background work and returns its error once.
	stopApp := func() error {
		cancelApp()
		if !appRunning {
			return nil
		}
		appRunning = false
		if runErr := <-appDone; runErr != nil {
			return fmt.Errorf("%s: %w", name, runErr)
		}
		return nil
	}
	select {
	case err := <-done:
		return errors.Join(fmt.Errorf("serve: %w", err), stopApp())
	case runErr := <-appDone:
		// The background work ended on its own: drain and report it.
		appRunning = false
		if runErr == nil {
			runErr = errors.New("stopped")
		}
		appErr = fmt.Errorf("%s: %w", name, runErr)
	case <-ctx.Done():
	}
	readiness.begin()
	defer func() { err = errors.Join(appErr, err, stopApp()) }()
	drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(drain); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve during shutdown: %w", err)
	}
	return nil
}

type readinessDrain struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
}

func newReadinessDrain() *readinessDrain {
	ctx, cancel := context.WithCancel(context.Background())
	return &readinessDrain{ctx: ctx, cancel: cancel}
}

func (d *readinessDrain) begin() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cancel()
}

// withEndpoint serves h, when set, at GET path next to next. The path is
// outside the public surface.
func withEndpoint(next http.Handler, path string, h http.Handler) http.Handler {
	if h == nil {
		return next
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+path, h)
	mux.Handle("/", next)
	return mux
}

func routes(drain *readinessDrain, deps dependencies, app http.Handler) http.Handler {
	mux := http.NewServeMux()
	if app != nil {
		mux.Handle(appPrefix, app)
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		if drain.ctx.Err() == nil {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(drain.ctx, cancel)
			defer stop()
			if ready(ctx, deps) {
				// Commit the 200 before drain begins, or refuse it after.
				drain.mu.Lock()
				if drain.ctx.Err() == nil {
					w.WriteHeader(http.StatusOK)
					drain.mu.Unlock()
					return
				}
				drain.mu.Unlock()
			}
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	return mux
}

func dependencyURLs(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}
	values := strings.Split(raw, ",")
	for i, value := range values {
		value = strings.TrimSpace(value)
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("READINESS_URLS entry %d must be an absolute HTTP(S) URL", i+1)
		}
		values[i] = value
	}
	return values, nil
}

func ready(parent context.Context, deps dependencies) bool {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	results := make(chan error, len(deps.checks))
	for _, check := range deps.checks {
		go func(check checkFunc) { results <- check(ctx) }(check)
	}
	// Every check gets its time, also after one failed: the metric of each
	// dependency tells which ones are down.
	ok := true
	for range deps.checks {
		select {
		case err := <-results:
			ok = ok && err == nil
		case <-ctx.Done():
			return false
		}
	}
	return ok && ctx.Err() == nil
}

func probe(ctx context.Context, endpoint string, httpClient *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("invalid probe request")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return errors.New("probe request failed")
	}
	if err := resp.Body.Close(); err != nil {
		return fmt.Errorf("close probe response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("probe returned HTTP %d", resp.StatusCode)
	}
	return nil
}
