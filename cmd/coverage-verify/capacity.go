package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func join(parts []string) string { return strings.Join(parts, "; ") }

// window is one observation interval of scenario 7.
type window struct {
	name       string
	from, to   time.Time
	partitions []string
}

// healthyPartitions is scenario 7: in every recorded window, each listed
// partition has an upsert on its JetStream subject at least every 3 s.
func (h *harness) healthyPartitions(context.Context) (string, error) {
	if len(h.healthy) == 0 {
		return "", errors.New("no window was recorded")
	}
	var obs []string
	var failed []string
	for _, w := range h.healthy {
		var worst time.Duration
		worstP := ""
		for _, p := range w.partitions {
			prev := w.from
			for _, u := range h.bus.messages(w.from, w.to, func(u published) bool { return u.partition == p && u.kind == "upsert" }) {
				if d := u.at.Sub(prev); d > worst {
					worst, worstP = d, p
				}
				prev = u.at
			}
			if d := w.to.Sub(prev); d > worst {
				worst, worstP = d, p
			}
		}
		obs = append(obs, fmt.Sprintf("%s: %d partitions over %s, longest silence %s (%s)",
			w.name, len(w.partitions), w.to.Sub(w.from).Round(time.Second), worst.Round(10*time.Millisecond), worstP))
		if worst > 3*time.Second {
			failed = append(failed, w.name)
		}
	}
	if len(failed) > 0 {
		return join(obs), fmt.Errorf("a partition went 3 s without an upsert in %v", failed)
	}
	return join(obs), nil
}

// apiReplicas is scenario 8: each replica's REST snapshot must equal the
// other replica's stream state at the same epoch and cursor.
func (h *harness) apiReplicas(ctx context.Context) (string, error) {
	var streams []*stream
	for _, api := range h.apis {
		s, err := h.dial(ctx, api)
		if err != nil {
			return "", err
		}
		defer s.close()
		streams = append(streams, s)
	}
	if err := sleep(ctx, 2*time.Second); err != nil {
		return "", err
	}
	compared := 0
	for round := range 5 {
		for i, api := range h.apis {
			snap, err := h.rest(ctx, api)
			if err != nil {
				return "", err
			}
			other := streams[1-i]
			var state []string
			if err := waitUntil(ctx, 5*time.Second, func() (bool, error) {
				var ok bool
				state, ok = other.stateAt(snap.Epoch, snap.Cursor)
				return ok, fmt.Errorf("the other replica's stream did not cover %s/%d", snap.Epoch, snap.Cursor)
			}); err != nil {
				return "", fmt.Errorf("round %d, %s: %w", round, api.name, err)
			}
			if !slices.Equal(state, snap.episodes()) {
				return "", fmt.Errorf("%s snapshot at %s/%d %v differs from the other replica's stream %v",
					api.name, snap.Epoch, snap.Cursor, snap.episodes(), state)
			}
			compared++
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%d REST snapshots, each equal to the other replica's stream at its epoch and cursor", compared), nil
}

// pairExpansion derives from the topology how many venue pairs there are
// and how many (pair, view) results one venue book state re-prices on
// average: n-1 pairs of its asset in every view, weighted by the venues
// that publish.
func (h *harness) pairExpansion() (pairs int, repriced float64) {
	views := 0
	for _, p := range h.topo.Presets {
		views += len(p.Sizes)
	}
	books, results := 0, 0
	for _, a := range h.topo.Assets {
		n := len(a.Venues)
		pairs += n * (n - 1) / 2
		books += n
		results += n * (n - 1) * views
	}
	return pairs, float64(results) / float64(max(1, books))
}

// capacity is scenario 11. It also writes the capacity evidence.
func (h *harness) capacity(context.Context) (string, error) {
	samples := h.backlog.all()
	if len(samples) < 2 {
		return "", errors.New("no backlog samples")
	}
	longest, runStart := time.Duration(0), int64(0)
	peak := uint64(0)
	for _, s := range samples {
		peak = max(peak, s.ProjectionPending)
		if s.ProjectionPending <= 100 {
			runStart = 0
			continue
		}
		if runStart == 0 {
			runStart = s.At
		}
		// A run spans from its first sample to one interval past its last.
		longest = max(longest, time.Duration(s.At-runStart)*time.Millisecond+time.Second)
	}
	first, last := samples[0], samples[len(samples)-1]
	span := time.Duration(last.At-first.At) * time.Millisecond
	rate := func(a, b uint64) float64 { return float64(b-a) / span.Seconds() }
	from, to := time.UnixMilli(first.At), time.UnixMilli(last.At)
	mutations := len(h.bus.messages(from, to, func(p published) bool { return p.kind != "epoch" }))
	markers := len(h.bus.messages(from, to, func(p published) bool { return p.kind == "epoch" }))
	pairs, repriced := h.pairExpansion()
	// Per book state over the whole run: the observer counts book states
	// from its start.
	states := h.bus.states()
	runMutations := len(h.bus.messages(time.Time{}, time.Now(), func(p published) bool { return p.kind != "epoch" }))
	ev := map[string]any{
		"window_seconds":                              span.Seconds(),
		"history_msgs_per_second":                     rate(first.HistoryFloor, last.HistoryFloor),
		"projection_msgs_per_second":                  rate(first.ProjectionFloor, last.ProjectionFloor),
		"published_mutations_per_second":              float64(mutations) / span.Seconds(),
		"book_states":                                 states,
		"mutations_per_book_state":                    float64(runMutations) / float64(max(1, states)),
		"venue_pairs":                                 pairs,
		"pair_views_repriced_per_book_state":          repriced,
		"markers":                                     markers,
		"markers_per_hour":                            float64(markers) / span.Hours(),
		"projection_backlog_peak":                     peak,
		"projection_backlog_longest_over_100_seconds": longest.Seconds(),
		"backlog_curve":                               samples,
	}
	data, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(h.env.evidence, "capacity.json"), data, 0o644); err != nil {
		return "", err
	}
	delete(ev, "backlog_curve")
	h.extra["capacity"] = ev
	obs := fmt.Sprintf("projection %.0f msgs/s, history %.0f msgs/s over %s; %.2f mutations per book state (%.2f pair views re-priced per book state); %d markers in the window; projection backlog peak %d, longest above 100: %s",
		ev["projection_msgs_per_second"], ev["history_msgs_per_second"], span.Round(time.Second), ev["mutations_per_book_state"], repriced, markers, peak, longest)
	if longest > 10*time.Second {
		return obs, errors.New("the projection backlog stayed above 100 for more than 10 s")
	}
	return obs, nil
}
