package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/signals"
)

// epochsOf maps an engine's held partitions to their epochs.
func epochsOf(st lifecycle.Status) map[string]int64 {
	out := map[string]int64{}
	for _, r := range st.Rows {
		out[r.Partition] = r.Epoch
	}
	return out
}

// hasEpoch matches lifecycle messages under any of the given epochs.
func hasEpoch(epochs map[string]int64) func(published) bool {
	return func(p published) bool { return epochs[p.partition] == p.epoch }
}

// waitFenced waits until engine-b reports its grace self-fence and returns
// when it stopped its rows (its first release log line after the cut). A
// caller may come late (5b watches until past the grace); the wait then
// still gets a few polls, and the log time decides.
func (h *harness) waitFenced(ctx context.Context, cut time.Time) (time.Time, error) {
	b := h.engines[engineB]
	if err := waitUntil(ctx, max(time.Until(cut.Add(grace+5*time.Second)), 5*time.Second), func() (bool, error) {
		st, err := b.partitions()
		return err == nil && st.Fenced && !st.Ready && len(st.Rows) == 0, fmt.Errorf("engine-b not fenced: %+v %v", st, err)
	}); err != nil {
		return time.Time{}, err
	}
	lines, err := b.logLines(cut, "row released", "ownership grace expired")
	if err != nil || len(lines) == 0 {
		return time.Time{}, fmt.Errorf("engine-b logged no grace release (%v)", err)
	}
	at := lines[0].at
	if at.Sub(cut) > grace+2*time.Second {
		err = fmt.Errorf("self-fence %s after the cut, want within the grace (%s) plus one poll", at.Sub(cut).Round(100*time.Millisecond), grace)
	}
	return at, err
}

// quietAfter checks that nothing is published under the given epochs from
// one second after the fence for three seconds.
func (h *harness) quietAfter(ctx context.Context, fenced time.Time, epochs map[string]int64) error {
	from := fenced.Add(time.Second)
	if err := sleep(ctx, time.Until(from.Add(3*time.Second))); err != nil {
		return err
	}
	if late := h.bus.messages(from, time.Now(), hasEpoch(epochs)); len(late) > 0 {
		return fmt.Errorf("%d messages under engine-b's old epochs after its self-fence, first on %s", len(late), late[0].partition)
	}
	return nil
}

// reclaimed restores engine-b's login and waits until it serves every row
// it still owns under a higher epoch.
func (h *harness) reclaimed(ctx context.Context, before map[string]int64, except string) (string, error) {
	if err := h.restoreEngineB(ctx); err != nil {
		return "", err
	}
	b := h.engines[engineB]
	var now map[string]int64
	err := waitUntil(ctx, 30*time.Second, func() (bool, error) {
		st, err := b.partitions()
		if err != nil || !st.Ready {
			return false, fmt.Errorf("engine-b not ready: %v", err)
		}
		now = epochsOf(st)
		for p, e := range before {
			if p != except && now[p] <= e {
				return false, fmt.Errorf("%s at epoch %d, want above %d", p, now[p], e)
			}
		}
		return true, nil
	})
	return fmt.Sprintf("after the restore engine-b re-claimed %d partitions under higher epochs", len(now)), err
}

// storeLost is scenario 9.
func (h *harness) storeLost(ctx context.Context) (string, error) {
	st, err := h.engines[engineB].partitions()
	if err != nil {
		return "", err
	}
	before := epochsOf(st)
	cut := time.Now()
	if err := h.cutOffEngineB(ctx); err != nil {
		return "", err
	}
	defer func() { _ = h.restoreEngineB(ctx) }()
	var obs []string
	// Within the grace engine-b still calculates, and engine-a's consumers
	// apply its mutations.
	if err := sleep(ctx, grace-3*time.Second); err != nil {
		return "", err
	}
	applied := map[string]bool{}
	for _, e := range h.log.since(cut.Add(time.Second), func(e logEntry) bool { return !e.withdraw }) {
		if p := partitionOf(e.episode); before[p] == signals.EpisodeEpoch(e.episode) {
			applied[p] = true
		}
	}
	obs = append(obs, fmt.Sprintf("between 1 s and %s after the cut %d of %d engine-b partitions reached Redis", grace-3*time.Second, len(applied), len(before)))
	if len(applied) != len(before) {
		return join(obs), errors.New("engine-b's partitions stopped reaching Redis before the grace ended")
	}
	fenced, err := h.waitFenced(ctx, cut)
	obs = append(obs, fmt.Sprintf("self-fenced %s after the cut", fenced.Sub(cut).Round(100*time.Millisecond)))
	if err != nil {
		return join(obs), err
	}
	if err := h.quietAfter(ctx, fenced, before); err != nil {
		return join(obs), err
	}
	obs = append(obs, "nothing published under its epochs afterwards")
	restored := time.Now()
	r, err := h.reclaimed(ctx, before, "")
	obs = append(obs, r)
	h.healthy = append(h.healthy, window{"9", cut, restored, h.owned(engineA, ghost)})
	if err != nil {
		return join(obs), err
	}
	resumed, err := h.resumed(ctx, restored)
	obs = append(obs, resumed)
	return join(obs), err
}

// resumed waits until every engine-b partition has a Redis upsert under
// its current epoch after the given time.
func (h *harness) resumed(ctx context.Context, after time.Time) (string, error) {
	st, err := h.engines[engineB].partitions()
	if err != nil {
		return "", err
	}
	now := epochsOf(st)
	var missing []string
	err = waitUntil(ctx, 20*time.Second, func() (bool, error) {
		seen := map[string]bool{}
		for _, e := range h.log.since(after, func(e logEntry) bool { return !e.withdraw }) {
			if p := partitionOf(e.episode); now[p] == signals.EpisodeEpoch(e.episode) {
				seen[p] = true
			}
		}
		missing = missing[:0]
		for p := range now {
			if !seen[p] {
				missing = append(missing, p)
			}
		}
		return len(missing) == 0, fmt.Errorf("no signal under the new epoch for %v", missing)
	})
	return fmt.Sprintf("signals of all %d engine-b partitions back in Redis under the new epochs", len(now)), err
}

// zombieRedisRestart is scenario 5b.
func (h *harness) zombieRedisRestart(ctx context.Context) (string, error) {
	a, b := h.engines[engineA], h.engines[engineB]
	st, err := b.partitions()
	if err != nil {
		return "", err
	}
	before := epochsOf(st)
	ezb, ok := before[zombied]
	if !ok {
		return "", fmt.Errorf("engine-b does not serve %s", zombied)
	}
	cut := time.Now()
	if err := h.cutOffEngineB(ctx); err != nil {
		return "", err
	}
	defer func() { _ = h.restoreEngineB(ctx) }()
	from, err := h.streamSeq(ctx)
	if err != nil {
		return "", err
	}
	if _, err := h.partitionctl(ctx, "handover", zombied, engineB, engineA); err != nil {
		return "", err
	}
	eza, err := waitServed(ctx, a, zombied, 5*time.Second)
	if err != nil {
		return "", err
	}
	// The raise must be committed and served before Redis loses it, so
	// the check below starts from a fenced projection.
	marker, err := h.firstMarker(ctx, zombied, eza, from)
	if err != nil {
		return "", err
	}
	if err := h.waitRaiseServed(ctx, marker, 10*time.Second); err != nil {
		return "", err
	}
	oldProjection, _, err := h.store.Head(ctx)
	if err != nil {
		return "", err
	}
	restart := time.Now()
	if err := h.composeCmd(ctx, "restart", "redis"); err != nil {
		return "", err
	}
	obs := []string{fmt.Sprintf("%s handed from cut-off engine-b (epoch %d) to engine-a (epoch %d, marker seq %d served by both APIs); Redis restarted", zombied, ezb, eza, marker)}

	// From the Redis restart on (the new projection epoch) until the
	// zombie is fenced and quiet, no engine-b episode of the partition may
	// appear in either API.
	zombie := func(id string) bool { return partitionOf(id) == zombied && signals.EpisodeEpoch(id) == ezb }
	checks, returned := 0, time.Time{}
	for time.Now().Before(cut.Add(grace + 5*time.Second)) {
		for _, api := range h.apis {
			s, err := h.rest(ctx, api)
			if err != nil || s.Epoch == oldProjection {
				continue // Redis or the mirror still restarting
			}
			checks++
			for _, id := range s.episodes() {
				if zombie(id) {
					return join(obs), fmt.Errorf("%s serves zombie episode %s", api.name, id)
				}
				if returned.IsZero() && partitionOf(id) == zombied && signals.EpisodeEpoch(id) == eza {
					returned = time.Now()
				}
			}
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return join(obs), err
		}
	}
	logged := h.log.since(restart, func(e logEntry) bool { return e.epoch != oldProjection && partitionOf(e.episode) == zombied })
	for _, e := range logged {
		if zombie(e.episode) {
			return join(obs), fmt.Errorf("redis log of the new projection epoch holds zombie episode %s", e.episode)
		}
	}
	// The zombie's publishes count only while the new projection epoch
	// could have taken them.
	newEpoch := h.log.since(restart, func(e logEntry) bool { return e.epoch != oldProjection })
	var zombiePubs []published
	if len(newEpoch) > 0 {
		zombiePubs = h.bus.messages(newEpoch[0].at, time.Now(), func(p published) bool { return p.partition == zombied && p.epoch == ezb && p.kind != "epoch" })
	}
	obs = append(obs, fmt.Sprintf("%d API snapshots and %d log entries of %s under the new projection epoch without a zombie episode, while the zombie published %d mutations under it",
		checks, len(logged), zombied, len(zombiePubs)))
	if len(zombiePubs) == 0 || checks == 0 {
		return join(obs), errors.New("inconclusive: the zombie published nothing under the new projection epoch, or no snapshot of it was read")
	}
	if returned.IsZero() {
		return join(obs), errors.New("engine-a's signals of the partition did not return after the restart")
	}
	obs = append(obs, fmt.Sprintf("engine-a's signals back %s after the restart", returned.Sub(restart).Round(100*time.Millisecond)))

	fenced, err := h.waitFenced(ctx, cut)
	obs = append(obs, fmt.Sprintf("engine-b self-fenced %s after the cut", fenced.Sub(cut).Round(100*time.Millisecond)))
	if err != nil {
		return join(obs), err
	}
	if err := h.quietAfter(ctx, fenced, before); err != nil {
		return join(obs), err
	}
	restored := time.Now()
	r, err := h.reclaimed(ctx, before, zombied)
	obs = append(obs, r)
	h.healthy = append(h.healthy, window{"5b", cut, restored, h.owned(engineA, ghost, zombied)})
	if err != nil {
		return join(obs), err
	}
	h.owners[zombied] = engineA
	if st, err = b.partitions(); err == nil {
		if _, held := rowOf(st, zombied); held {
			return join(obs), fmt.Errorf("engine-b took %s back", zombied)
		}
	}
	equal, err := h.historyEqualsRedis(ctx, zombied)
	obs = append(obs, equal)
	return join(obs), err
}
