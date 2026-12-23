package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/qaproc"
	"github.com/mioxin/arb-info/internal/signals"
)

// streamMsg is one SIGNALS message of a partition, in stream order.
type streamMsg struct {
	seq   uint64
	kind  string // upsert, withdraw or epoch
	epoch int64
}

// partitionMessages reads a partition's messages with stream sequences in
// [from, to].
func (h *harness) partitionMessages(ctx context.Context, p string, from, to uint64) ([]streamMsg, error) {
	stream, err := h.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return nil, err
	}
	cons, err := stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{
			signals.Subject(signals.TypeUpsert, p), signals.Subject(signals.TypeWithdraw, p), signals.Subject(signals.TypeEpoch, p),
		},
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   from,
	})
	if err != nil {
		return nil, err
	}
	var out []streamMsg
	for {
		batch, err := cons.Fetch(500, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return nil, err
		}
		n := 0
		for m := range batch.Messages() {
			n++
			meta, err := m.Metadata()
			if err != nil {
				return nil, err
			}
			if meta.Sequence.Stream > to {
				return out, nil
			}
			ev, err := signals.Decode(m.Data())
			if err != nil {
				return nil, fmt.Errorf("stream seq %d: %w", meta.Sequence.Stream, err)
			}
			kind := map[string]string{signals.TypeUpsert: "upsert", signals.TypeWithdraw: "withdraw", signals.TypeEpoch: "epoch"}[ev.Type]
			out = append(out, streamMsg{seq: meta.Sequence.Stream, kind: kind, epoch: signals.ParseEpoch(ev.Epoch)})
		}
		if batch.Error() != nil {
			return nil, batch.Error()
		}
		if n == 0 {
			return out, nil
		}
	}
}

// rowOf returns a held row of an engine status.
func rowOf(st lifecycle.Status, p string) (lifecycle.HeldStatus, bool) {
	for _, r := range st.Rows {
		if r.Partition == p {
			return r, true
		}
	}
	return lifecycle.HeldStatus{}, false
}

// waitServed waits until an engine serves a partition and returns its
// epoch.
func waitServed(ctx context.Context, e *qaproc.Process, p string, timeout time.Duration) (int64, error) {
	var epoch int64
	err := waitUntil(ctx, timeout, func() (bool, error) {
		st, err := partitions(e)
		if err != nil {
			return false, err
		}
		r, ok := rowOf(st, p)
		epoch = r.Epoch
		return ok && r.Started, fmt.Errorf("%s does not serve %s yet", e.Name, p)
	})
	return epoch, err
}

// oldEpisode reports whether an episode belongs to partition p under an
// epoch below e.
func oldEpisode(id, p string, e int64) bool {
	return partitionOf(id) == p && signals.EpisodeEpoch(id) < e
}

// reorderedHandover is scenario 5a.
func (h *harness) reorderedHandover(ctx context.Context) (string, error) {
	a, b := h.engines[engineA], h.engines[engineB]
	ea, err := waitServed(ctx, a, moved, time.Second)
	if err != nil {
		return "", err
	}
	// Without open engine-a episodes the close would prove nothing.
	if err := waitUntil(ctx, 30*time.Second, func() (bool, error) {
		open, err := h.redisOpen(ctx, moved, time.Now().UnixMilli())
		return len(open) > 0, fmt.Errorf("no open %s episode in Redis (%v)", moved, err)
	}); err != nil {
		return "", err
	}
	from, err := h.streamSeq(ctx)
	if err != nil {
		return "", err
	}
	start := time.Now()
	if _, err := h.partitionctl(ctx, "handover", moved, engineA, engineB); err != nil {
		return "", err
	}
	eb, err := waitServed(ctx, b, moved, 5*time.Second)
	if err != nil {
		return "", err
	}
	h.owners[moved] = engineB
	marker, err := h.firstMarker(ctx, moved, eb, from)
	if err != nil {
		return "", err
	}
	// Until every late engine-a message landed, nothing of engine-a may be
	// active after the marker: in Redis once the projection committed the
	// marker, in an API snapshot at or after the raise's cursor.
	watch, err := h.watchNoOldEpisodes(ctx, moved, eb, marker, time.Now().Add(movedDelay+3*time.Second))
	h.healthy = append(h.healthy, window{"5a", start, time.Now(), h.partitions(moved, ghost)})
	if err != nil {
		return watch, err
	}
	obs := []string{fmt.Sprintf("%s handed over: engine-a epoch %d -> engine-b epoch %d (marker seq %d)", moved, ea, eb, marker), watch}

	last, err := h.streamSeq(ctx)
	if err != nil {
		return join(obs), err
	}
	msgs, err := h.partitionMessages(ctx, moved, from, last)
	if err != nil {
		return join(obs), err
	}
	firstB, late := uint64(0), 0
	for _, m := range msgs {
		switch {
		case m.kind != "epoch" && m.epoch == eb && firstB == 0:
			firstB = m.seq
		case m.kind != "epoch" && m.epoch == ea && firstB != 0:
			late++
		}
	}
	obs = append(obs, fmt.Sprintf("engine-b's first mutation at seq %d; %d engine-a messages after it", firstB, late))
	if firstB == 0 || late == 0 {
		return join(obs), errors.New("inconclusive: no engine-a message landed after engine-b's first mutation")
	}
	if err := h.waitConsumed(ctx, last, 60*time.Second); err != nil {
		return join(obs), err
	}
	var fenced, lastFenced int64
	if err := h.pool.QueryRow(ctx, `
		SELECT fenced_count, coalesce(last_fenced_seq, 0) FROM arb.signal_partition_epochs WHERE partition = $1`, moved).Scan(&fenced, &lastFenced); err != nil {
		return join(obs), err
	}
	obs = append(obs, fmt.Sprintf("history fenced_count %d, last fenced seq %d", fenced, lastFenced))
	if lastFenced <= int64(marker) {
		return join(obs), errors.New("history fenced no message after the raise")
	}
	parity, err := h.closeParity(ctx, moved, eb, marker, start)
	obs = append(obs, parity)
	if err != nil {
		return join(obs), err
	}
	equal, err := h.historyEqualsRedis(ctx, moved)
	obs = append(obs, equal)
	if err != nil {
		return join(obs), err
	}
	if code, err := status(a, "/ready", nil); code != 200 {
		return join(obs), fmt.Errorf("engine-a not ready after the handover: %d %v", code, err)
	}
	return join(obs), nil
}

// firstMarker finds the stream sequence of the first marker of epoch e of
// partition p at or after from.
func (h *harness) firstMarker(ctx context.Context, p string, e int64, from uint64) (uint64, error) {
	last, err := h.streamSeq(ctx)
	if err != nil {
		return 0, err
	}
	msgs, err := h.partitionMessages(ctx, p, from, last)
	if err != nil {
		return 0, err
	}
	for _, m := range msgs {
		if m.kind == "epoch" && m.epoch == e {
			return m.seq, nil
		}
	}
	return 0, fmt.Errorf("no marker of %s at epoch %d in the stream", p, e)
}

// raiseView returns the projection epoch and default-view cursor once the
// projection consumer acknowledged the raising marker; ok is false before.
func (h *harness) raiseView(ctx context.Context, marker uint64) (epoch string, cursor int64, ok bool, err error) {
	if st, err := h.consumer(ctx, "projection"); err != nil || st.ackFloor < marker {
		return "", 0, false, nil // not yet, or the broker is briefly unavailable
	}
	snap, err := h.store.Snapshot(ctx)
	if err != nil {
		return "", 0, false, err
	}
	return snap.Epoch, snap.Cursors[h.topo.Default.Key()], true, nil
}

// afterRaise reports whether an API snapshot is at or after the raise.
func afterRaise(s snapshot, epoch string, cursor int64) bool {
	return s.Epoch == epoch && s.Cursor >= cursor
}

// waitRaiseServed waits until the projection committed the raising marker
// and both APIs serve a view at or after it.
func (h *harness) waitRaiseServed(ctx context.Context, marker uint64, timeout time.Duration) error {
	var epoch string
	var cursor int64
	if err := waitUntil(ctx, timeout, func() (bool, error) {
		var ok bool
		var err error
		epoch, cursor, ok, err = h.raiseView(ctx, marker)
		return ok, fmt.Errorf("projection has not committed marker seq %d (%v)", marker, err)
	}); err != nil {
		return err
	}
	return waitUntil(ctx, timeout, func() (bool, error) {
		for _, api := range h.apis {
			s, err := h.rest(ctx, api)
			if err != nil || !afterRaise(s, epoch, cursor) {
				return false, fmt.Errorf("%s at %s/%d, not yet at the raise %s/%d (%v)", api.Name, s.Epoch, s.Cursor, epoch, cursor, err)
			}
		}
		return true, nil
	})
}

// watchNoOldEpisodes polls Redis and both APIs every 200 ms until the
// deadline and fails on any unexpired episode of p below epoch e once the
// projection committed the raising marker.
func (h *harness) watchNoOldEpisodes(ctx context.Context, p string, e int64, marker uint64, deadline time.Time) (string, error) {
	raised, raiseEpoch, raiseCursor := false, "", int64(0)
	redisChecks, apiChecks := 0, 0
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for time.Now().Before(deadline) {
		if !raised {
			var err error
			if raiseEpoch, raiseCursor, raised, err = h.raiseView(ctx, marker); err != nil {
				return "", err
			}
		}
		if raised {
			open, err := h.redisOpen(ctx, p, time.Now().UnixMilli())
			if err != nil {
				return "", err
			}
			for _, id := range open {
				if oldEpisode(id, p, e) {
					return "", fmt.Errorf("redis holds %s after the marker", id)
				}
			}
			redisChecks++
			for _, api := range h.apis {
				s, err := h.rest(ctx, api)
				if err != nil || !afterRaise(s, raiseEpoch, raiseCursor) {
					continue // unavailable, or a view from before the raise
				}
				for _, id := range s.episodes() {
					if oldEpisode(id, p, e) {
						return "", fmt.Errorf("%s serves %s at cursor %d after the raise at %d", api.Name, id, s.Cursor, raiseCursor)
					}
				}
				apiChecks++
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-t.C:
		}
	}
	obs := fmt.Sprintf("no older-epoch episode in %d Redis and %d API snapshots after the raise", redisChecks, apiChecks)
	if !raised || apiChecks == 0 {
		return obs, errors.New("inconclusive: the raise or a later API snapshot was never observed")
	}
	return obs, nil
}

// closeParity compares the history close rows of a raising marker with
// the Redis withdraw log entries it wrote: same episodes, revisions and
// withdrawal JSON.
func (h *harness) closeParity(ctx context.Context, p string, e int64, marker uint64, since time.Time) (string, error) {
	type row struct {
		revision int64
		payload  any
	}
	hist := map[string]row{}
	rows, err := h.pool.Query(ctx, `
		SELECT episode_id, revision, payload FROM arb.signal_events
		WHERE partition = $1 AND stream_seq = $2 AND event_type = 'signal.withdraw.v1'`, p, int64(marker))
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id string
		var r row
		var raw []byte
		if err := rows.Scan(&id, &r.revision, &raw); err != nil {
			rows.Close()
			return "", err
		}
		if err := json.Unmarshal(raw, &r.payload); err != nil {
			rows.Close()
			return "", err
		}
		hist[id] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	red := map[string]row{}
	for _, le := range h.log.since(since, func(le logEntry) bool { return le.withdraw && oldEpisode(le.episode, p, e) }) {
		var w struct {
			Epoch    string `json:"epoch"`
			Revision int64  `json:"revision"`
		}
		var payload any
		if json.Unmarshal(le.change, &w) != nil || json.Unmarshal(le.change, &payload) != nil {
			return "", fmt.Errorf("undecodable withdraw entry of %s", le.episode)
		}
		if signals.ParseEpoch(w.Epoch) == e {
			red[le.episode] = row{w.Revision, payload}
		}
	}
	obs := fmt.Sprintf("raise closed %d episodes in history and %d in the Redis log", len(hist), len(red))
	switch {
	case len(hist) == 0:
		return obs, errors.New("inconclusive: the raise closed nothing")
	case !reflect.DeepEqual(hist, red):
		return obs, fmt.Errorf("close rows differ: history %v, redis %v", hist, red)
	}
	return obs + ", identical (episode, revision, withdrawal)", nil
}
