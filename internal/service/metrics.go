package service

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/mioxin/arb-info/internal/metrics"
)

// unmatchedRoute is the route label of a request that no route took, so a
// client cannot create label values.
const unmatchedRoute = "unmatched"

// metricsHandler serves the runtime's collectors and those given from a
// registry of its own. Two collectors of one name and label set are an
// error.
func metricsHandler(cs ...prometheus.Collector) (http.Handler, error) {
	reg := prometheus.NewRegistry()
	cs = append(cs, clock(), collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	for _, c := range cs {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("register metrics: %w", err)
		}
	}
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		// One broken collector must not hide the others.
		ErrorHandling:       promhttp.ContinueOnError,
		ErrorLog:            slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
		MaxRequestsInFlight: 4,
	}), nil
}

// clock reports the time of this process. Whoever collects the metrics notes
// its own time with every value, so the clocks of two processes can be
// compared without a connection between them.
func clock() prometheus.Collector {
	return metrics.Gauge("arb_clock_timestamp_seconds", "The time of this process when it answered.", nil,
		func() float64 { return metrics.Seconds(time.Now().UnixMilli()) })
}

// expectedProcesses reports the setting EXPECTED_PROCESSES, by default 1: how
// many processes of this service the installation starts. Whoever collects the
// metrics counts the processes that answer, but cannot know how many are
// missing.
func expectedProcesses(raw string) (prometheus.Collector, error) {
	n := uint64(1)
	if raw != "" {
		var err error
		if n, err = strconv.ParseUint(raw, 10, 16); err != nil || n == 0 {
			return nil, errors.New("EXPECTED_PROCESSES must be a whole number from 1 to 65535")
		}
	}
	return metrics.Gauge("arb_expected_processes", "How many processes of this service should run.", nil,
		func() float64 { return float64(n) }), nil
}

func newRequestDuration() *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "arb_http_request_duration_seconds",
		Help: "Time to answer a request under /v1/. A stream counts until its upgrade.",
		// The server ends a response after 3 s.
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5},
	}, []string{"route", "code"})
}

// instrument measures every request of app. The route is the pattern that
// matched, never the path: the muxes note it in the request that they get.
// promhttp's middleware would need one wrapper for each route, and measures
// a stream until it ends.
func instrument(duration *prometheus.HistogramVec, app http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		rec.observe = func(code int) {
			route := r.Pattern
			// appPrefix alone: refused before any route was looked up.
			if route == "" || route == appPrefix {
				route = unmatchedRoute
			}
			duration.WithLabelValues(route, fmt.Sprint(code)).Observe(time.Since(start).Seconds())
		}
		returned := false
		defer func() {
			switch {
			case rec.code == http.StatusSwitchingProtocols:
				// Observed at the upgrade.
			case rec.code != 0:
				rec.observe(rec.code)
			case returned:
				rec.observe(http.StatusOK)
			default: // a panic: the server drops the connection
				rec.observe(http.StatusInternalServerError)
			}
		}()
		app.ServeHTTP(rec, r)
		returned = true
	})
}

// recorder notes the status code of a response.
type recorder struct {
	http.ResponseWriter
	code    int
	observe func(code int)
}

func (r *recorder) WriteHeader(code int) {
	// An informational answer precedes the real one, except for an upgrade.
	if r.code == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		r.code = code
		if code == http.StatusSwitchingProtocols {
			r.observe(code)
		}
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap gives http.ResponseController and the WebSocket library the
// server's own writer.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
