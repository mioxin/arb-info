package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
)

type dependencyResponse func(*http.Request) (*http.Response, error)

func (f dependencyResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestProbeRoutes(t *testing.T) {
	drain := newReadinessDrain()
	defer drain.begin()
	healthy := routes(drain, dependencies{}, nil)
	transport := dependencyResponse(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		if r.URL.Path == "/down" {
			status = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	httpClient := &http.Client{Transport: transport}
	httpCheck := func(endpoint string) checkFunc {
		return func(ctx context.Context) error {
			return probe(ctx, endpoint, httpClient)
		}
	}
	available := routes(drain, dependencies{
		checks: []checkFunc{httpCheck("http://dependency/available")},
	}, nil)
	failing := routes(drain, dependencies{
		checks: []checkFunc{
			httpCheck("http://dependency/available"),
			httpCheck("http://dependency/down"),
		},
	}, nil)
	nativeFailing := routes(drain, dependencies{
		checks: []checkFunc{func(context.Context) error {
			return errors.New("dependency unavailable")
		}},
	}, nil)
	cases := []struct {
		name    string
		handler http.Handler
		path    string
		want    int
	}{
		{name: "healthy", handler: healthy, path: "/health", want: http.StatusOK},
		{name: "standalone ready", handler: healthy, path: "/ready", want: http.StatusOK},
		{name: "available dependency", handler: available, path: "/ready", want: http.StatusOK},
		{name: "failed dependency remains live", handler: failing, path: "/health", want: http.StatusOK},
		{name: "failed dependency blocks readiness", handler: failing, path: "/ready", want: http.StatusServiceUnavailable},
		{name: "failed native dependency remains live", handler: nativeFailing, path: "/health", want: http.StatusOK},
		{name: "failed native dependency blocks readiness", handler: nativeFailing, path: "/ready", want: http.StatusServiceUnavailable},
		{name: "unknown route", handler: healthy, path: "/v1/signals", want: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			tc.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if response.Code != tc.want {
				t.Fatalf("GET %s returned %d, want %d", tc.path, response.Code, tc.want)
			}
		})
	}
	drain.begin()
	response := httptest.NewRecorder()
	healthy.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining readiness returned %d", response.Code)
	}
}

func TestReadinessStartsIndependentChecksBeforeEitherCompletes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drain := newReadinessDrain()
		defer drain.begin()
		release := make(chan struct{})
		started := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		checks := make([]checkFunc, 0, len(started))
		for _, signal := range started {
			checks = append(checks, func(context.Context) error {
				close(signal)
				<-release
				return nil
			})
		}
		handler := routes(drain, dependencies{checks: checks}, nil)
		response := httptest.NewRecorder()
		responded := make(chan struct{})
		go func() {
			defer close(responded)
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
		}()

		synctest.Wait()
		for i, signal := range started {
			select {
			case <-signal:
			default:
				t.Errorf("check %d did not start while both checks were held", i+1)
			}
		}
		// Release even on failure so a serial handler can finish.
		close(release)
		<-responded
		if response.Code != http.StatusOK {
			t.Errorf("readiness after both checks returned %d, want 200", response.Code)
		}
	})
}

func TestInFlightReadinessFailsDuringDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		drain := newReadinessDrain()
		defer drain.begin()
		started := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})
		handler := routes(drain, dependencies{checks: []checkFunc{func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-release
			close(finished)
			return nil
		}}}, nil)
		response := httptest.NewRecorder()
		responded := make(chan struct{})
		go func() {
			defer close(responded)
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
		}()

		<-started
		drain.begin()
		synctest.Wait()
		select {
		case <-canceled:
		default:
			t.Error("drain did not cancel the in-flight dependency")
		}
		close(release)
		<-finished
		<-responded
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("readiness during drain returned %d, want 503", response.Code)
		}
	})
}

func TestWithEndpoint(t *testing.T) {
	drain := newReadinessDrain()
	defer drain.begin()
	app := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	status := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "status") })
	h := withEndpoint(routes(drain, dependencies{}, app), "/status", status)
	for path, want := range map[string]int{"/status": http.StatusOK, "/health": http.StatusOK, "/v1/x": http.StatusTeapot} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("GET %s: %d, want %d", path, rec.Code, want)
		}
	}
	rec := httptest.NewRecorder()
	withEndpoint(routes(drain, dependencies{}, app), "/status", nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /status without a status handler: %d, want 404", rec.Code)
	}
}
