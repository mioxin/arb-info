package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type dependencyResponse func(*http.Request) (*http.Response, error)

func (f dependencyResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestProbeRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	healthy := routes(ctx, dependencies{httpClient: client})
	transport := dependencyResponse(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		if r.URL.Path == "/down" {
			status = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	httpClient := &http.Client{Transport: transport}
	available := routes(ctx, dependencies{
		endpoints:  []string{"http://dependency/available"},
		httpClient: httpClient,
	})
	failing := routes(ctx, dependencies{
		endpoints:  []string{"http://dependency/available", "http://dependency/down"},
		httpClient: httpClient,
	})
	nativeFailing := routes(ctx, dependencies{
		httpClient: httpClient,
		checks: []checkFunc{func(context.Context) error {
			return errors.New("dependency unavailable")
		}},
	})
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
	cancel()
	response := httptest.NewRecorder()
	healthy.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining readiness returned %d", response.Code)
	}
}
