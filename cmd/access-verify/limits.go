package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const (
	// The API's limits (docs/reference/limits.md), per replica.
	requestBurst      = 100
	streamsPerAccount = 5
	streamsPerReplica = 200
)

// exhaust sends requests with the credentials of c until one is refused and
// says which one it was, counting the ones already used.
func (h *harness) exhaust(ctx context.Context, replica int, c call, used int) (first int, err error) {
	c.method, c.path = "GET", "/v1/settings"
	for i := used + 1; i <= 5*requestBurst; i++ {
		r, err := h.do(ctx, replica, c)
		if err != nil {
			return 0, err
		}
		switch r.status {
		case http.StatusOK:
		case http.StatusTooManyRequests:
			if i <= requestBurst {
				return i, fmt.Errorf("429 at request %d, inside the burst of %d", i, requestBurst)
			}
			if r.header.Get("Retry-After") != "1" {
				return i, fmt.Errorf("429 with Retry-After %q, want 1", r.header.Get("Retry-After"))
			}
			return i, nil
		default:
			return i, fmt.Errorf("request %d: status %d", i, r.status)
		}
	}
	return 0, fmt.Errorf("no 429 within %d requests", 5*requestBurst)
}

func (h *harness) requestLimit(ctx context.Context) (string, error) {
	m, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	other, err := h.member(ctx)
	if err != nil {
		return "", err
	}
	k, err := h.newKey(ctx, m, "read")
	if err != nil {
		return "", err
	}
	byKey, err := h.exhaust(ctx, 0, call{key: k.secret}, 0)
	if err != nil {
		return "", fmt.Errorf("key: %w", err)
	}
	settings := func(c call) call { c.method, c.path = "GET", "/v1/settings"; return c }
	for _, c := range []struct {
		who     string
		replica int
		call    call
	}{
		{"the session of the same user", 0, call{cookie: m.cookie}},
		{"another user", 0, call{cookie: other.cookie}},
		{"the key on replica 2", 1, call{key: k.secret}},
	} {
		if _, err := h.expect(ctx, c.replica, settings(c.call), http.StatusOK); err != nil {
			return "", fmt.Errorf("%s: %w", c.who, err)
		}
	}
	// The session has created the key and passed the check above.
	bySession, err := h.exhaust(ctx, 0, call{cookie: m.cookie}, 2)
	if err != nil {
		return "", fmt.Errorf("session: %w", err)
	}
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/v1/keys", http.StatusOK},
		{"DELETE", "/v1/keys/" + k.id, http.StatusNoContent},
		{"POST", "/v1/auth/logout", http.StatusNoContent},
	} {
		if _, err := h.expect(ctx, 0, call{method: c.method, path: c.path, cookie: m.cookie}, c.want); err != nil {
			return "", fmt.Errorf("without requests left: %w", err)
		}
	}
	return fmt.Sprintf("first 429 at request %d of the key and %d of the session (Retry-After 1 s); the user's session, another user and replica 2 were not affected; without requests left the user revoked the key and logged out", byKey, bySession), nil
}

func (h *harness) streamCap(ctx context.Context) (string, error) {
	if err := h.wantMetric(ctx, 0, "arb_api_streams_open", 0); err != nil {
		return "", fmt.Errorf("before the check: %w", err)
	}
	var streams []*stream
	defer func() {
		for _, s := range streams {
			s.conn.CloseNow()
		}
	}()
	for range streamsPerReplica / streamsPerAccount {
		m, err := h.member(ctx, "api")
		if err != nil {
			return "", err
		}
		for range streamsPerAccount {
			s, err := h.open(ctx, 0, m.cookie, "")
			if err != nil {
				return "", fmt.Errorf("stream %d: %w", len(streams)+1, err)
			}
			streams = append(streams, s)
		}
	}
	memory, err := h.metric(ctx, 0, "process_resident_memory_bytes")
	if err != nil {
		return "", err
	}
	late, err := h.member(ctx, "api")
	if err != nil {
		return "", err
	}
	// Over plain HTTP the same checks answer as for the upgrade.
	r, err := h.expect(ctx, 0, call{method: "GET", path: "/v1/stream", cookie: late.cookie}, http.StatusServiceUnavailable)
	if err != nil {
		return "", err
	}
	if r.header.Get("Retry-After") != "5" {
		return "", fmt.Errorf("503 with Retry-After %q, want 5", r.header.Get("Retry-After"))
	}
	if err := h.wantMetric(ctx, 0, `arb_api_refused_total{reason="all_streams"}`, 1); err != nil {
		return "", err
	}
	elsewhere, err := h.open(ctx, 1, late.cookie, "")
	if err != nil {
		return "", fmt.Errorf("replica 2: %w", err)
	}
	streams = append(streams, elsewhere)
	streams[0].conn.CloseNow()
	for deadline := time.Now().Add(revocationBound); ; time.Sleep(50 * time.Millisecond) {
		s, err := h.open(ctx, 0, late.cookie, "")
		if err == nil {
			streams = append(streams, s)
			break
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("after one stream ended: %w", err)
		}
	}
	return fmt.Sprintf("%d streams open, the next one 503 (Retry-After 5 s), accepted by replica 2, and by replica 1 after one ended; memory of the API with %d idle streams %.0f MiB",
		streamsPerReplica, streamsPerReplica, memory/(1<<20)), nil
}

// metric reads one series, written as in the output of /metrics.
func (h *harness) metric(ctx context.Context, replica int, series string) (float64, error) {
	r, err := h.expect(ctx, replica, call{method: "GET", path: "/metrics"}, http.StatusOK)
	if err != nil {
		return 0, err
	}
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`).FindSubmatch(r.body)
	if m == nil {
		return 0, errors.New(series + " is not shown")
	}
	return strconv.ParseFloat(string(m[1]), 64)
}

func (h *harness) wantMetric(ctx context.Context, replica int, series string, want float64) error {
	got, err := h.metric(ctx, replica, series)
	if err == nil && got != want {
		err = fmt.Errorf("%s is %v, want %v", series, got, want)
	}
	return err
}
