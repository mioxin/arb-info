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
)

const probeTimeout = time.Second

var client = &http.Client{
	Timeout: probeTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func Main(name string) {
	if err := run(name); err != nil {
		slog.Error("service failed", "service", name, "error", err)
		os.Exit(1)
	}
}

func run(name string) (err error) {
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	deps, err := configuredDependencies(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := deps.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	readiness := newReadinessDrain()
	defer readiness.begin()
	server := &http.Server{
		Addr:              addr,
		Handler:           routes(readiness, deps),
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
	select {
	case err := <-done:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	readiness.begin()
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

func routes(drain *readinessDrain, deps dependencies) http.Handler {
	mux := http.NewServeMux()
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
	for range deps.checks {
		select {
		case err := <-results:
			if err != nil {
				return false
			}
		case <-ctx.Done():
			return false
		}
	}
	return ctx.Err() == nil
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
