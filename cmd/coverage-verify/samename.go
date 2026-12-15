package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mioxin/arb-info/internal/partition"
)

// claimTimes reads when each of an instance's rows was last taken
// (database time; the containers share the host clock).
func (h *harness) claimTimes(ctx context.Context, instance string) (map[string]time.Time, error) {
	rows, err := h.pool.Query(ctx, `SELECT partition, updated_at FROM arb.partition_assignments WHERE owner = $1`, instance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var p string
		var at time.Time
		if err := rows.Scan(&p, &at); err != nil {
			return nil, err
		}
		out[p] = at
	}
	return out, rows.Err()
}

// waitReleased waits until a process holds no row any more.
func waitReleased(ctx context.Context, p *process, timeout time.Duration) error {
	return waitUntil(ctx, timeout, func() (bool, error) {
		st, err := p.partitions()
		return err == nil && len(st.Rows) == 0, fmt.Errorf("%s still holds %d rows (%v)", p.name, len(st.Rows), err)
	})
}

// sameNameEngine is scenario 10a.
func (h *harness) sameNameEngine(ctx context.Context) (string, error) {
	first := h.engines[engineB]
	st, err := first.partitions()
	if err != nil {
		return "", err
	}
	before := epochsOf(st)
	if len(before) == 0 {
		return "", errors.New("engine-b serves no row: nothing to take over")
	}
	start := time.Now()
	second, err := h.startEngine(ctx, engineB+"-2", engineB)
	if err != nil {
		second.stop()
		return "", err
	}
	if err := waitReleased(ctx, first, 5*time.Second); err != nil {
		second.stop()
		return "", err
	}
	h.engines[engineB] = second
	defer first.stop()
	claimed, err := h.claimTimes(ctx, engineB)
	if err != nil {
		return "", err
	}
	released, err := first.logLines(start, "row released", "ownership changed")
	if err != nil {
		return "", err
	}
	var slowest time.Duration
	for p := range before {
		var at time.Time
		for _, l := range released {
			if containsAll(l.text, []string{"partition=" + p + " "}) {
				at = l.at
			}
		}
		if at.IsZero() {
			return "", fmt.Errorf("the first engine-b never logged releasing %s", p)
		}
		slowest = max(slowest, at.Sub(claimed[p]))
	}
	st, err = second.partitions()
	if err != nil {
		return "", err
	}
	after := epochsOf(st)
	for p, e := range after {
		if before[p] == e {
			return "", fmt.Errorf("both processes served %s at epoch %d", p, e)
		}
	}
	lastRelease := released[len(released)-1].at
	if err := h.quietAfter(ctx, lastRelease, before); err != nil {
		return "", err
	}
	obs := fmt.Sprintf("second engine-b took %d rows under new epochs; the first released each within %s of its claim and published nothing under its epochs afterwards",
		len(after), slowest.Round(time.Millisecond))
	if slowest > 2*time.Second {
		return obs, errors.New("release took longer than 2 s")
	}
	return obs, nil
}

// sameNameConsumerHost is scenario 10b.
func (h *harness) sameNameConsumerHost(ctx context.Context) (string, error) {
	first := h.engines[engineA]
	gaps, err := h.streamGaps(ctx)
	if err != nil {
		return "", err
	}
	start := time.Now()
	second, err := h.startEngine(ctx, engineA+"-2", engineA)
	if err != nil {
		second.stop()
		return "", err
	}
	if err := waitReleased(ctx, first, 5*time.Second); err != nil {
		second.stop()
		return "", err
	}
	h.engines[engineA] = second
	defer first.stop()
	// Let the new holder pull for a while before judging the overlap.
	if err := sleep(ctx, 5*time.Second); err != nil {
		return "", err
	}
	stopped, err := first.logLines(start, "row released", "partition="+partition.Consumers)
	if err != nil {
		return "", err
	}
	acquired, err := second.logLines(start, "consumer role acquired")
	if err != nil {
		return "", err
	}
	displaced, err := second.logLines(start, "displaced consumer session stopped")
	if err != nil {
		return "", err
	}
	if len(stopped) != 1 || len(acquired) != 1 || len(displaced) != 1 {
		return "", fmt.Errorf("want one stop of the first, one start of the second after the displaced holder stopped; got %d, %d, %d",
			len(stopped), len(acquired), len(displaced))
	}
	handoff := acquired[0].at.Sub(stopped[0].at)
	obs := []string{fmt.Sprintf("the first logged releasing %s, the second acquired the consumer role %s later", partition.Consumers, handoff.Round(time.Millisecond))}
	if handoff <= 0 {
		return join(obs), errors.New("the second consumer host acquired the role before the first released it")
	}
	for _, p := range []*process{first, second} {
		for _, needle := range []string{"stream sequence went back", "projection stream gap"} {
			if lines, err := p.logLines(start, needle); err != nil || len(lines) > 0 {
				return join(obs), fmt.Errorf("%s logged %q %d times (%v)", p.name, needle, len(lines), err)
			}
		}
	}
	after, err := h.streamGaps(ctx)
	if err != nil {
		return join(obs), err
	}
	if after != gaps {
		return join(obs), fmt.Errorf("stream gap rows %d -> %d", gaps, after)
	}
	n, err := h.contiguousCursors(start)
	obs = append(obs, fmt.Sprintf("no rewind or gap log, no new stream gap row, %d log entries with contiguous view cursors", n))
	return join(obs), err
}

func (h *harness) streamGaps(ctx context.Context) (int64, error) {
	var n int64
	err := h.pool.QueryRow(ctx, `SELECT count(*) FROM arb.signal_history_gaps WHERE kind = 'stream'`).Scan(&n)
	return n, err
}

// contiguousCursors checks that every view's cursor grows by one per log
// entry within a projection epoch since the given time.
func (h *harness) contiguousCursors(since time.Time) (int, error) {
	entries := h.log.since(since, func(logEntry) bool { return true })
	last := map[string]int64{}
	for _, e := range entries {
		key := e.epoch + "|" + e.view
		if prev, ok := last[key]; ok && e.cursor != prev+1 {
			return len(entries), fmt.Errorf("view %s cursor %d after %d", key, e.cursor, prev)
		}
		last[key] = e.cursor
	}
	if len(entries) == 0 {
		return 0, errors.New("no log entries during the overlap")
	}
	return len(entries), nil
}
