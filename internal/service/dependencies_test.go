package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func clearDependencyEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{"READINESS_URLS", "POSTGRES_DSN", "REDIS_URL", "S3_ENDPOINT", "S3_BUCKET"} {
		t.Setenv(key, "")
	}
}

func TestConfiguredDependenciesRejectsMalformedCredentialsWithoutDisclosure(t *testing.T) {
	const secret = "synthetic-probe-password"
	for _, tc := range []struct {
		setting string
		value   string
	}{
		{"POSTGRES_DSN", "postgres://arb:" + secret + "@localhost/db?target_session_attrs=" + secret},
		{"REDIS_URL", "redis://arb:" + secret + "@localhost:badport/0"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			clearDependencyEnvironment(t)
			t.Setenv(tc.setting, tc.value)

			_, err := configuredDependencies(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.setting) {
				t.Fatalf("startup must reject malformed %s and identify that setting", tc.setting)
			}
			for cause := err; cause != nil; cause = errors.Unwrap(cause) {
				if strings.Contains(cause.Error(), secret) {
					t.Fatalf("startup error for %s exposed the synthetic credential", tc.setting)
				}
			}
		})
	}
}

func TestConfiguredDependenciesRejectsInvalidS3Endpoint(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"two endpoints", "http://s3.local, https://other.local"},
		{"missing host", "https:///bucket"},
		{"unsupported scheme", "ftp://s3.local"},
		{"relative endpoint", "s3.local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearDependencyEnvironment(t)
			t.Setenv("S3_BUCKET", "bucket")
			t.Setenv("S3_ENDPOINT", tc.value)
			t.Setenv("AWS_REGION", "us-east-1")

			_, err := configuredDependencies(t.Context())
			if err == nil || !strings.Contains(err.Error(), "S3_ENDPOINT") {
				t.Fatalf("startup must reject %q and identify S3_ENDPOINT", tc.value)
			}
		})
	}
}

func TestConfiguredDependenciesBuildsHTTPChecksOnceAndProbesLive(t *testing.T) {
	clearDependencyEnvironment(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("READINESS_URLS", server.URL)

	deps, err := configuredDependencies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(deps.checks) != 1 {
		t.Fatalf("configured checks = %d, want 1", len(deps.checks))
	}
	for range 2 {
		if !ready(t.Context(), deps) {
			t.Fatal("configured HTTP dependency reported not ready")
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("HTTP probes = %d, want 2 live probes", got)
	}
}

func TestS3ReadinessUsesStartupConfigurationAndLiveBucketChecks(t *testing.T) {
	clearDependencyEnvironment(t)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "startup-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "startup-secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	var bucketStatus atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/readiness" ||
			!strings.Contains(r.Header.Get("Authorization"), "Credential=startup-key/") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(int(bucketStatus.Load()))
	}))
	defer server.Close()
	t.Setenv("S3_BUCKET", "readiness")
	t.Setenv("S3_ENDPOINT", " "+server.URL+" ")
	deps, err := configuredDependencies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "changed-key")

	for _, tc := range []struct {
		name      string
		bucket    int
		wantReady bool
	}{
		{"available", http.StatusOK, true},
		{"gone", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucketStatus.Store(int32(tc.bucket))
			if got := ready(t.Context(), deps); got != tc.wantReady {
				t.Fatalf("readiness = %t, want %t", got, tc.wantReady)
			}
		})
	}
}

func TestRedisProbeDeadlineStopsWorkerAndClosesSocket(t *testing.T) {
	clearDependencyEnvironment(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	}()
	t.Setenv("REDIS_URL", "redis://"+listener.Addr().String()+"?read_timeout=5s")
	deps, err := configuredDependencies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := deps.close(); err != nil {
			t.Error(err)
		}
	}()

	peer := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			peer <- err
			return
		}
		err = conn.SetReadDeadline(time.Now().Add(probeTimeout))
		if err == nil {
			var written int64
			written, err = io.Copy(io.Discard, conn) // Consume Redis traffic without replying.
			if err == nil && written == 0 {
				err = errors.New("probe never sent a Redis command")
			}
		}
		peer <- errors.Join(err, conn.Close())
	}()
	ctx, cancel := context.WithTimeout(t.Context(), probeTimeout/4)
	defer cancel()
	worker := make(chan error, 1)
	go func() { worker <- deps.checks[0](ctx) }()

	select {
	case err := <-worker:
		if err == nil {
			t.Error("Redis probe reported success without a reply")
		}
	case <-time.After(3 * probeTimeout / 4):
		t.Error("Redis probe worker outlived its context")
	}
	select {
	case err := <-peer:
		if err != nil {
			t.Errorf("unresponsive Redis peer did not observe socket cleanup: %v", err)
		}
	case <-time.After(probeTimeout):
		t.Error("unresponsive Redis peer did not finish")
	}
}
