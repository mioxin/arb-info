package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// measured returns what the duration histogram holds, as "route code count" lines.
func measured(t *testing.T, h *prometheus.HistogramVec) []string {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(h)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range families {
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out = append(out, fmt.Sprintf("%s %s %d", labels["route"], labels["code"], m.GetHistogram().GetSampleCount()))
		}
	}
	return out
}

// The route label is the matched pattern, and every request that matched
// none shares one value, whatever its path and method.
func TestInstrumentRoutes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /v1/keys/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /v1/clock", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /v1/panic", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	for _, tc := range []struct {
		method, path, site string
		want               string
	}{
		{http.MethodDelete, "/v1/keys/7b0c", "", "DELETE /v1/keys/{id} 204 1"},
		{http.MethodGet, "/v1/clock?user=u1", "", "GET /v1/clock 200 1"},
		{http.MethodHead, "/v1/clock", "", "GET /v1/clock 200 1"},
		{http.MethodGet, "/v1/users/u1", "", "unmatched 404 1"},
		{http.MethodPost, "/v1/clock", "", "unmatched 405 1"},
		{"BREW", "/v1/clock", "", "unmatched 405 1"},
		// Refused before the inner mux looked up a route.
		{http.MethodDelete, "/v1/keys/7b0c", "cross-site", "unmatched 403 1"},
		{http.MethodGet, "/v1/panic", "", "GET /v1/panic 500 1"},
	} {
		t.Run(tc.method+" "+tc.path+tc.site, func(t *testing.T) {
			duration := newRequestDuration()
			drain := newReadinessDrain()
			defer drain.begin()
			h := routes(drain, dependencies{}, instrument(duration, http.NewCrossOriginProtection().Handler(mux)))
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			func() {
				defer func() { _ = recover() }()
				h.ServeHTTP(httptest.NewRecorder(), req)
			}()
			if got := measured(t, duration); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("measured %q, want %q", got, tc.want)
			}
		})
	}
}

// A WebSocket still upgrades through the middleware, and is measured once,
// at the upgrade.
func TestInstrumentStream(t *testing.T) {
	duration := newRequestDuration()
	mux := http.NewServeMux()
	finish := make(chan struct{})
	mux.HandleFunc("GET /v1/stream", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		<-finish
		conn.Close(websocket.StatusNormalClosure, "")
	})
	h := instrument(duration, mux)
	returned := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	conn, _, err := websocket.Dial(t.Context(), srv.URL+"/v1/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	const want = "GET /v1/stream 101 1"
	if got := measured(t, duration); len(got) != 1 || got[0] != want {
		t.Errorf("open stream measured %q, want %q", got, want)
	}
	close(finish)
	_, _, _ = conn.Read(t.Context()) // the close frame
	<-returned
	if got := measured(t, duration); len(got) != 1 || got[0] != want {
		t.Errorf("closed stream measured %q, want %q", got, want)
	}
}

// Each check reports its own result, and a caller that went away says
// nothing about the dependency.
func TestReadinessMetric(t *testing.T) {
	deps := dependencies{up: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "up"}, []string{"check"})}
	var postgres error
	deps.check("postgres", func(ctx context.Context) error { return errors.Join(postgres, ctx.Err()) })
	deps.check("redis", func(ctx context.Context) error { return ctx.Err() })
	expect := func(step string, postgres, redis float64) {
		t.Helper()
		if got := testutil.ToFloat64(deps.up.WithLabelValues("postgres")); got != postgres {
			t.Errorf("%s: postgres %v, want %v", step, got, postgres)
		}
		if got := testutil.ToFloat64(deps.up.WithLabelValues("redis")); got != redis {
			t.Errorf("%s: redis %v, want %v", step, got, redis)
		}
	}
	if !ready(t.Context(), deps) {
		t.Fatal("not ready with all checks passing")
	}
	expect("all up", 1, 1)
	postgres = errors.New("down")
	if ready(t.Context(), deps) {
		t.Fatal("ready with a failed check")
	}
	expect("postgres down", 0, 1)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	ready(gone, deps)
	expect("caller gone", 0, 1)
}

// The clock is read at every scrape, in parts of a second: the alert compares
// it to half a second.
func TestClock(t *testing.T) {
	c := clock()
	for range 2 {
		before := time.Now().UnixMilli()
		got := testutil.ToFloat64(c)
		after := time.Now().UnixMilli()
		if got < float64(before)/1000 || got > float64(after)/1000 {
			t.Fatalf("the clock shows %.3f, want %d to %d ms", got, before, after)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestExpectedProcesses(t *testing.T) {
	for raw, want := range map[string]float64{"": 1, "1": 1, "3": 3} {
		c, err := expectedProcesses(raw)
		if err != nil {
			t.Errorf("EXPECTED_PROCESSES=%s refused: %v", raw, err)
		} else if got := testutil.ToFloat64(c); got != want {
			t.Errorf("EXPECTED_PROCESSES=%s shows %v, want %v", raw, got, want)
		}
	}
	for _, raw := range []string{"0", "-1", "1.5", "two", "65536"} {
		if _, err := expectedProcesses(raw); err == nil {
			t.Errorf("EXPECTED_PROCESSES=%s accepted", raw)
		}
	}
}

func TestListenPprof(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "[::]:0", "localhost:0", "192.0.2.1:0", "[::ffff:192.0.2.1]:0", "127.0.0.1", "1"} {
		if l, err := listenPprof(addr); err == nil {
			l.Close()
			t.Errorf("PPROF_ADDR=%s accepted", addr)
		}
	}
	l, err := listenPprof("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// startService runs a whole service with a one-route App and returns the
// error of its end. stop ends it.
func startService(t *testing.T, addr string) (stop func() error) {
	t.Helper()
	args := os.Args
	os.Args = args[:1]
	t.Cleanup(func() { os.Args = args })
	t.Setenv("HTTP_ADDR", addr)
	end := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- run("test", func(context.Context) (App, error) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/clock", func(http.ResponseWriter, *http.Request) {})
			return App{Routes: mux, Run: func(context.Context) error { <-end; return nil }}, nil
		})
	}()
	return func() error { close(end); return <-done }
}

func get(t *testing.T, method, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// A running service shows its metrics at GET /metrics only, never under the
// public prefix, and its profiles only at PPROF_ADDR.
func TestServiceEndpoints(t *testing.T) {
	addr, profiles := freeAddr(t), freeAddr(t)
	t.Setenv("PPROF_ADDR", profiles)
	stop := startService(t, addr)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if code, _ := get(t, http.MethodGet, "http://"+addr+"/v1/clock"); code == http.StatusOK {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the service did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, tc := range []struct {
		method, url string
		code        int
		has, hasNot string
	}{
		{http.MethodGet, addr + "/metrics", 200, `arb_http_request_duration_seconds_count{code="200",route="GET /v1/clock"} 1`, "/metrics"},
		{http.MethodPost, addr + "/metrics", 404, "", "go_goroutines"},
		{http.MethodGet, addr + "/v1/metrics", 404, "", "go_goroutines"},
		{http.MethodGet, addr + "/v1/%2e%2e/metrics", 404, "", "go_goroutines"},
		{http.MethodGet, addr + "/debug/pprof/", 404, "", "goroutine"},
		{http.MethodGet, profiles + "/debug/pprof/", 200, "goroutine", "go_goroutines"},
		{http.MethodGet, profiles + "/metrics", 404, "", "go_goroutines"},
	} {
		code, body := get(t, tc.method, "http://"+tc.url)
		if code != tc.code || !strings.Contains(body, tc.has) || strings.Contains(body, tc.hasNot) {
			t.Errorf("%s %s: %d, want %d with %q and without %q in\n%s", tc.method, tc.url, code, tc.code, tc.has, tc.hasNot, body)
		}
	}
	if err := stop(); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("service ended with %v", err)
	}
	if code, _ := get(t, http.MethodGet, "http://"+profiles+"/debug/pprof/"); code != 0 {
		t.Errorf("profiles still served after the end: %d", code)
	}
}

// An address that others can reach stops the service at its start.
func TestServiceRefusesPublicPprof(t *testing.T) {
	t.Setenv("PPROF_ADDR", "0.0.0.0:0")
	stop := startService(t, "127.0.0.1:0")
	if err := stop(); err == nil || !strings.Contains(err.Error(), "PPROF_ADDR must be a loopback IP address") {
		t.Fatalf("started with a public PPROF_ADDR: %v", err)
	}
}
