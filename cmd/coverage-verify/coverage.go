package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/signals"
)

// venuesOf returns the buy and sell venue of an episode ID
// (<epoch>.<partition>.<preset>.<size>-<buy>-buy-<sell>-sell-<ms>-<n>).
func venuesOf(episodeID string) (buy, sell string) {
	parts := strings.SplitN(episodeID, ".", 4)
	if len(parts) < 4 {
		return "", ""
	}
	f := strings.Split(parts[3], "-")
	if len(f) < 5 || f[2] != "buy" || f[4] != "sell" {
		return "", ""
	}
	return f[1], f[3]
}

// involves reports whether an episode trades on any of the venues.
func involves(episodeID string, venues ...string) bool {
	buy, sell := venuesOf(episodeID)
	return slices.Contains(venues, buy) || slices.Contains(venues, sell)
}

// pairKey names an unordered venue pair of a partition.
func pairKey(partition, a, b string) string {
	if a > b {
		a, b = b, a
	}
	return partition + ":" + a + "/" + b
}

// expectedPairs lists every venue pair of every asset the feeds cover on
// all its venues (the ghost asset is left out: one of its markets is never
// fed).
func (h *harness) expectedPairs() []string {
	var out []string
	for _, a := range h.topo.Assets {
		p, _ := signals.Partition(a.AssetID)
		if p == ghost {
			continue
		}
		for i, v := range a.Venues {
			for _, w := range a.Venues[i+1:] {
				out = append(out, pairKey(p, v, w))
			}
		}
	}
	slices.Sort(out)
	return out
}

// partitions lists the topology's partitions minus the excluded ones.
func (h *harness) partitions(exclude ...string) []string {
	var out []string
	for _, a := range h.topo.Assets {
		p, _ := signals.Partition(a.AssetID)
		if !slices.Contains(exclude, p) {
			out = append(out, p)
		}
	}
	return out
}

// owned lists the partitions the file gives an instance, minus the
// excluded ones.
func (h *harness) owned(instance string, exclude ...string) []string {
	var out []string
	for _, p := range h.partitions(exclude...) {
		if h.owners[p] == instance {
			out = append(out, p)
		}
	}
	return out
}

func (h *harness) coverage(ctx context.Context) (string, error) {
	fed := map[string][]string{} // venue -> base asset IDs
	for _, path := range h.env.feedsFiles {
		f, err := marketdata.LoadFeeds(path)
		if err != nil {
			return "", err
		}
		for _, m := range f.Markets {
			fed[m.Exchange] = append(fed[m.Exchange], m.BaseAssetID)
		}
	}
	want := h.expectedPairs()
	var missing []string
	err := waitUntil(ctx, 90*time.Second, func() (bool, error) {
		missing = missing[:0]
		seen := h.bus.marketsByVenue()
		for venue, assets := range fed {
			reconnect, gap := false, false
			for _, a := range assets {
				ms, ok := seen[venue][a]
				if !ok || !ms.ready {
					missing = append(missing, "ready "+venue+" "+a)
				}
				reconnect = reconnect || ms.reconnectRecovered
				gap = gap || ms.gapRecovered
			}
			if !reconnect {
				missing = append(missing, "reconnect recovery on "+venue)
			}
			if !gap {
				missing = append(missing, "gap recovery on "+venue)
			}
		}
		got := map[string]bool{}
		for _, e := range h.log.since(time.Time{}, func(e logEntry) bool { return !e.withdraw }) {
			buy, sell := venuesOf(e.episode)
			got[pairKey(partitionOf(e.episode), buy, sell)] = true
		}
		for _, k := range want {
			if !got[k] {
				missing = append(missing, "signal for "+k)
			}
		}
		return len(missing) == 0, errors.New("missing: " + strings.Join(missing, ", "))
	})
	markets := 0
	for _, assets := range fed {
		markets += len(assets)
	}
	obs := fmt.Sprintf("%d fed markets on %d venues (formats) ready, each venue recovered from a reconnect and a gap; %d venue pairs signalled",
		markets, len(fed), len(want))
	if err != nil {
		return "", err
	}
	return obs, nil
}

// staleEvidence is what scenario 2 hands to scenario 4: the episodes open
// on the stopped venues at the moment they stopped.
type staleEvidence struct {
	stoppedAt time.Time
	episodes  []string
}

// stopVenues stops market-data processes and returns the moment they were
// told to stop; their last book precedes it.
func (h *harness) stopVenues(venues ...string) time.Time {
	at := time.Now()
	for _, v := range venues {
		h.markets[v].stop()
	}
	return at
}

// withdrawBound is how long after a venue stops its episodes may remain:
// the freshness window, one sweep tick and the publish/consume/mirror path.
func (h *harness) withdrawBound() time.Duration {
	return time.Duration(h.topo.MaxAgeMS)*time.Millisecond + 250*time.Millisecond + 2*time.Second
}

func (h *harness) twoVenuesDown(ctx context.Context) (string, error) {
	api := h.apis[0]
	before, err := h.rest(ctx, api)
	if err != nil {
		return "", err
	}
	stopped := []string{"binance", "bybit"}
	at := h.stopVenues(stopped...)
	for _, id := range before.episodes() {
		if involves(id, stopped...) {
			h.stale.episodes = append(h.stale.episodes, id)
		}
	}
	h.stale.stoppedAt = at
	if len(h.stale.episodes) == 0 {
		return "", errors.New("no episode on binance or bybit was active before the stop")
	}
	var left []string
	if err := waitUntil(ctx, h.withdrawBound(), func() (bool, error) {
		s, err := h.rest(ctx, api)
		if err != nil {
			return false, err
		}
		left = slices.DeleteFunc(s.episodes(), func(id string) bool { return !involves(id, stopped...) })
		return len(left) == 0, fmt.Errorf("still active: %v", left)
	}); err != nil {
		return "", fmt.Errorf("episodes of the stopped venues not withdrawn within %s: %w", h.withdrawBound(), err)
	}
	took := time.Since(at)
	// The remaining pair keeps getting revisions on every asset. The window
	// outlasts one reconnect or gap of either remaining venue.
	window := time.Now()
	if err := sleep(ctx, revisionWindow); err != nil {
		return "", err
	}
	revised := map[string]bool{}
	for _, e := range h.log.since(window, func(e logEntry) bool { return !e.withdraw }) {
		if buy, sell := venuesOf(e.episode); pairKey("", buy, sell) == pairKey("", "okx", "bitget") {
			revised[partitionOf(e.episode)] = true
		}
	}
	var quiet []string
	for _, p := range h.partitions(ghost) {
		if !revised[p] {
			quiet = append(quiet, p)
		}
	}
	obs := fmt.Sprintf("%d episodes on binance/bybit withdrawn %s after the stop (bound %s); okx/bitget revised on %d assets in the next %s",
		len(h.stale.episodes), took.Round(10*time.Millisecond), h.withdrawBound(), len(revised), revisionWindow)
	if len(quiet) > 0 {
		return obs, fmt.Errorf("okx/bitget pair not revised on %v", quiet)
	}
	return obs, nil
}

// ending is how an episode ended: its withdraw reason and time, or "open".
type ending struct {
	reason string
	at     time.Time
}

// endings reads the history ending of the episodes that were still open
// at the given time.
func (h *harness) endings(ctx context.Context, ids []string, openAt time.Time) (map[string]ending, error) {
	rows, err := h.pool.Query(ctx, `
		SELECT episode_id, coalesce(withdraw_reason, 'open'), coalesce(withdrawn_at_ms, 0) FROM arb.signal_episodes
		WHERE episode_id = ANY($1) AND (withdrawn_at_ms IS NULL OR withdrawn_at_ms >= $2)`, ids, openAt.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ending{}
	for rows.Next() {
		var id, reason string
		var at int64
		if err := rows.Scan(&id, &reason, &at); err != nil {
			return nil, err
		}
		out[id] = ending{reason, time.UnixMilli(at)}
	}
	return out, rows.Err()
}

// assetOf maps a partition token back to its topology asset ID.
func (h *harness) assetOf(p string) string {
	for _, a := range h.topo.Assets {
		if q, _ := signals.Partition(a.AssetID); q == p {
			return a.AssetID
		}
	}
	return ""
}

// revisionWindow is longer than a synthetic reconnect (sync_for 1 s) or
// gap (1 s) plus the next book at 2 per second.
const revisionWindow = 6 * time.Second

func (h *harness) threeVenuesDown(ctx context.Context) (string, error) {
	at := h.stopVenues("okx")
	var n int
	if err := waitUntil(ctx, h.withdrawBound(), func() (bool, error) {
		for _, api := range h.apis {
			s, err := h.rest(ctx, api)
			if err != nil {
				return false, err
			}
			if n = len(s.Signals); n > 0 {
				return false, fmt.Errorf("%s serves %d signals", api.name, n)
			}
		}
		st, err := h.store.Snapshot(ctx)
		if err != nil {
			return false, err
		}
		n = len(st.Active)
		return n == 0, fmt.Errorf("redis holds %d active signals", n)
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("with only bitget left, no active signal in Redis or either API %s after the stop", time.Since(at).Round(10*time.Millisecond)), nil
}

func (h *harness) missingAndExpired(ctx context.Context) (string, error) {
	// The ghost asset's okx market is never fed: its only pair never
	// opens an episode, anywhere.
	var stored int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM arb.signal_episodes WHERE partition = $1`, ghost).Scan(&stored); err != nil {
		return "", err
	}
	logged := len(h.log.since(time.Time{}, func(e logEntry) bool { return partitionOf(e.episode) == ghost }))
	pubs := len(h.bus.messages(time.Time{}, time.Now(), func(p published) bool { return p.partition == ghost && p.kind != "epoch" }))
	if ms := h.bus.marketsByVenue()["binance"]["synthetic:GHOST"]; !ms.ready {
		return "", errors.New("the ghost asset's fed market was never ready: the check proves nothing")
	}
	obs := fmt.Sprintf("ghost (binance fed, okx missing): %d history episodes, %d log entries, %d published mutations", stored, logged, pubs)
	if stored+logged+pubs > 0 {
		return obs, errors.New("a market without a feed produced an episode")
	}
	// Books that went silent in scenario 2: an episode open at the stop
	// ends with stale_book, unless one of its legs turned invalid first (a
	// synthetic reconnect or gap of the remaining venue, or of the stopped
	// one right before its stop).
	if len(h.stale.episodes) == 0 {
		return obs, errors.New("scenario 2 left no stopped-venue episodes to check")
	}
	reasons := map[string]int{}
	var unexplained []string
	if err := waitUntil(ctx, 30*time.Second, func() (bool, error) {
		clear(reasons)
		unexplained = unexplained[:0]
		ends, err := h.endings(ctx, h.stale.episodes, h.stale.stoppedAt)
		if err != nil {
			return false, err
		}
		for id, end := range ends {
			reasons[end.reason]++
			if end.reason == "open" || end.reason == "stale_book" {
				continue
			}
			buy, sell := venuesOf(id)
			asset, from, to := h.assetOf(partitionOf(id)), h.stale.stoppedAt.Add(-time.Second), end.at.Add(250*time.Millisecond)
			if end.reason != "invalid_book" || !(h.bus.invalidBetween(buy, asset, from, to) || h.bus.invalidBetween(sell, asset, from, to)) {
				unexplained = append(unexplained, id+" "+end.reason)
			}
		}
		return reasons["open"] == 0, fmt.Errorf("reasons %v", reasons)
	}); err != nil {
		return obs, err
	}
	obs += fmt.Sprintf("; episodes open on the stopped venues at the stop ended with %v (invalid_book only where a leg's book turned invalid first)", reasons)
	switch {
	case reasons["stale_book"] == 0:
		return obs, errors.New("no stale_book withdrawal")
	case len(unexplained) > 0:
		return obs, fmt.Errorf("withdrawals other than stale_book without an invalid leg: %v", unexplained)
	}
	return obs, nil
}
