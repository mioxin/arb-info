package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/signals"
)

// The demo topology's views and their query parameters.
var views = []struct{ query, marker string }{
	{"", ".demo-preset-1.100-"},
	{"?requested_quote=1000.0", ".demo-preset-1.1000-"},
	{"?preset_version=demo-preset-2&requested_quote=500", ".demo-preset-2.500-"},
}

// activeSignals waits until the view serves at least one signal.
func (h *harness) activeSignals(ctx context.Context, query string, timeout time.Duration) (frame, error) {
	var f frame
	err := waitUntil(ctx, timeout, func() (bool, error) {
		var code int
		var err error
		f, code, err = h.rest(ctx, query)
		if err != nil {
			return false, err
		}
		return code == 200 && len(f.Signals) > 0, fmt.Errorf("status %d, %d signals", code, len(f.Signals))
	})
	return f, err
}

func (h *harness) presets(ctx context.Context) (string, error) {
	var obs []string
	for _, v := range views {
		f, err := h.activeSignals(ctx, v.query, 30*time.Second)
		if err != nil {
			return strings.Join(obs, "; "), fmt.Errorf("view %q: %w", v.query, err)
		}
		for _, id := range f.episodes() {
			if !strings.Contains(id, v.marker) {
				return strings.Join(obs, "; "), fmt.Errorf("view %q serves episode %s of another view", v.query, id)
			}
		}
		obs = append(obs, fmt.Sprintf("view%q cursor=%d signals=%d", v.query, f.Cursor, len(f.Signals)))
	}
	for _, q := range []string{"?requested_quote=250", "?preset_version=unknown", "?requested_quote=abc"} {
		_, code, err := h.rest(ctx, q)
		if err != nil || code != 400 {
			return strings.Join(obs, "; "), fmt.Errorf("REST %s: status %d %v", q, code, err)
		}
		code, err = h.wsStatus(ctx, q)
		if err != nil || code != 400 {
			return strings.Join(obs, "; "), fmt.Errorf("WS %s: status %d %v", q, code, err)
		}
	}
	obs = append(obs, "unknown size/preset: REST 400, WS 400")
	return strings.Join(obs, "; "), nil
}

func (h *harness) concurrentSnapshot(ctx context.Context) (string, error) {
	// Attach several clients while the feed revises the signals every
	// 100 ms, so snapshots race with deltas.
	var clients []*wsClient
	for range 5 {
		c, err := h.dial(ctx, "")
		if err != nil {
			return "", err
		}
		defer c.close()
		clients = append(clients, c)
		time.Sleep(37 * time.Millisecond)
	}
	time.Sleep(3 * time.Second)
	var obs []string
	for i, c := range clients {
		_, cursor, _, frames, violations, err := c.view()
		snaps := c.snapshots()
		if err != nil || len(snaps) == 0 || len(violations) > 0 || frames < 10 {
			return strings.Join(obs, "; "), fmt.Errorf("client %d: frames=%d snapshots=%d violations=%v err=%v", i, frames, len(snaps), violations, err)
		}
		obs = append(obs, fmt.Sprintf("client%d snapshot@%d then %d changes to %d", i, snaps[0].Cursor, frames-1, cursor))
	}
	return strings.Join(obs, "; "), nil
}

// lastUpsert returns the newest upsert of the stream and its message ID.
func (h *harness) lastUpsert(ctx context.Context) (*jetstream.RawStreamMsg, error) {
	stream, err := h.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return nil, err
	}
	return stream.GetLastMsgForSubject(ctx, signals.Subject(signals.TypeUpsert, "synthetic_BTC"))
}

func (h *harness) eventCount(ctx context.Context) (int64, error) {
	var n int64
	err := h.pool.QueryRow(ctx, `SELECT count(*) FROM arb.signal_events`).Scan(&n)
	return n, err
}

func (h *harness) duplicates(ctx context.Context) (string, error) {
	msg, err := h.lastUpsert(ctx)
	if err != nil {
		return "", err
	}
	id := msg.Header.Get(jetstream.MsgIDHeader)
	m := &nats.Msg{Subject: msg.Subject, Data: msg.Data, Header: nats.Header{}}
	m.Header.Set(jetstream.MsgIDHeader, id)
	ack, err := h.js.PublishMsg(ctx, m)
	if err != nil {
		return "", err
	}
	if !ack.Duplicate || ack.Sequence != msg.Sequence {
		return fmt.Sprintf("ack seq=%d duplicate=%v", ack.Sequence, ack.Duplicate), errors.New("republish was not deduplicated")
	}
	return fmt.Sprintf("republished %s: duplicate ack of stream seq %d, nothing new stored", id, ack.Sequence), nil
}

// replay publishes an upsert of the episode with an old revision under a
// fresh message ID, as a replay after the deduplication window would.
func (h *harness) replay(ctx context.Context, raw json.RawMessage, revision int64) error {
	var sig engine.Signal
	if err := json.Unmarshal(raw, &sig); err != nil {
		return err
	}
	sig.Revision = revision
	sig.ExpiresAtMS = time.Now().Add(time.Hour).UnixMilli()
	epoch, _, _ := strings.Cut(sig.EpisodeID, ".")
	data, typ, _, _, err := signals.Encode(engine.Upsert{Type: signals.TypeUpsert, Epoch: epoch, Signal: sig})
	if err != nil {
		return err
	}
	m := &nats.Msg{Subject: signals.Subject(typ, "synthetic_BTC"), Data: data, Header: nats.Header{}}
	m.Header.Set(jetstream.MsgIDHeader, signals.MsgID(sig.EpisodeID, revision)+"/qa-replay")
	_, err = h.js.PublishMsg(ctx, m)
	return err
}

func (h *harness) servedRevision(ctx context.Context, episode string) (int64, bool, error) {
	f, _, err := h.rest(ctx, "")
	if err != nil {
		return 0, false, err
	}
	for _, raw := range f.Signals {
		var s struct {
			EpisodeID string `json:"episode_id"`
			Revision  int64  `json:"revision"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, false, err
		}
		if s.EpisodeID == episode {
			return s.Revision, true, nil
		}
	}
	return 0, false, nil
}

func (h *harness) fencing(ctx context.Context) (string, error) {
	f, err := h.activeSignals(ctx, "", 30*time.Second)
	if err != nil {
		return "", err
	}
	raw := f.Signals[0]
	var head struct {
		EpisodeID string `json:"episode_id"`
		Revision  int64  `json:"revision"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return "", err
	}
	if head.Revision < 2 {
		time.Sleep(500 * time.Millisecond)
	}
	if err := h.replay(ctx, raw, 1); err != nil {
		return "", err
	}
	time.Sleep(time.Second)
	rev, ok, err := h.servedRevision(ctx, head.EpisodeID)
	if err != nil {
		return "", err
	}
	if ok && rev <= 1 {
		return fmt.Sprintf("episode %s served at revision %d", head.EpisodeID, rev), errors.New("older revision overwrote a newer one")
	}
	obs := fmt.Sprintf("older revision 1 of %s fenced (served revision %d)", head.EpisodeID, rev)

	// Withdraw everything, then replay an upsert older than the withdrawal.
	h.feed.setSpread(false)
	defer h.feed.setSpread(true)
	if err := waitUntil(ctx, 10*time.Second, func() (bool, error) {
		_, ok, err := h.servedRevision(ctx, head.EpisodeID)
		return err == nil && !ok, err
	}); err != nil {
		return obs, fmt.Errorf("episode not withdrawn: %w", err)
	}
	var last int64
	if err := waitUntil(ctx, 10*time.Second, func() (bool, error) {
		var reason *string
		err := h.pool.QueryRow(ctx, `SELECT last_revision, withdraw_reason FROM arb.signal_episodes WHERE episode_id = $1`, head.EpisodeID).Scan(&last, &reason)
		return err == nil && reason != nil, err
	}); err != nil {
		return obs, fmt.Errorf("history has no withdrawal: %w", err)
	}
	if err := h.replay(ctx, raw, last-1); err != nil {
		return obs, err
	}
	time.Sleep(time.Second)
	if _, ok, err := h.servedRevision(ctx, head.EpisodeID); err != nil || ok {
		return obs, fmt.Errorf("upsert after withdrawal resurrected the signal (err %v)", err)
	}
	var after int64
	if err := h.pool.QueryRow(ctx, `SELECT last_revision FROM arb.signal_episodes WHERE episode_id = $1`, head.EpisodeID).Scan(&after); err != nil || after != last {
		return obs, fmt.Errorf("history summary moved from %d to %d (%v)", last, after, err)
	}
	return obs + fmt.Sprintf("; upsert revision %d after withdrawal revision %d not served, history summary unchanged", last-1, last), nil
}

func (h *harness) lostLast(ctx context.Context) (string, error) {
	if _, err := h.activeSignals(ctx, "", 30*time.Second); err != nil {
		return "", err
	}
	c, err := h.dial(ctx, "")
	if err != nil {
		return "", err
	}
	defer c.close()
	time.Sleep(500 * time.Millisecond)
	h.feed.setSpread(false)
	defer h.feed.setSpread(true)
	// Wait for the view to go quiet: every signal withdrawn.
	if err := waitUntil(ctx, 10*time.Second, func() (bool, error) {
		_, _, active, _, _, err := c.view()
		return err == nil && len(active) == 0, err
	}); err != nil {
		return "", err
	}
	time.Sleep(time.Second)
	epoch, cursor, active, _, violations, err := c.view()
	if err != nil || len(violations) > 0 {
		return "", fmt.Errorf("stream client: %v %v", violations, err)
	}
	// The client lost the change at `cursor`: it holds cursor-1 and checks
	// the REST snapshot, which must be ahead and equal to the full state.
	snap, _, err := h.rest(ctx, "")
	if err != nil {
		return "", err
	}
	obs := fmt.Sprintf("client missed change %d; REST epoch=%s cursor=%d signals=%v", cursor, snap.Epoch, snap.Cursor, snap.episodes())
	if snap.Epoch != epoch || snap.Cursor != cursor || !slices.Equal(snap.episodes(), active) || snap.Cursor <= cursor-1 {
		return obs, fmt.Errorf("REST snapshot does not match the stream state %s/%d %v", epoch, cursor, active)
	}
	return obs, nil
}

type consumerState struct {
	pending, ackPending, redelivered int
	ackFloor                         uint64
}

func (h *harness) consumer(ctx context.Context, name string) (consumerState, error) {
	cons, err := h.js.Consumer(ctx, signals.StreamName, name)
	if err != nil {
		return consumerState{}, err
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return consumerState{}, err
	}
	return consumerState{int(info.NumPending), info.NumAckPending, info.NumRedelivered, info.AckFloor.Stream}, nil
}

func (h *harness) streamGaps(ctx context.Context) (int64, error) {
	var n int64
	err := h.pool.QueryRow(ctx, `SELECT count(*) FROM arb.signal_history_gaps WHERE kind = 'stream'`).Scan(&n)
	return n, err
}

func (h *harness) crashBeforeAck(ctx context.Context) (string, error) {
	var obs []string
	for _, name := range []string{"history", "projection"} {
		h.engine.Stop()
		crashed, err := h.startEngine(ctx, []string{"QA_ABANDON_ONCE=" + name})
		if crashed == nil {
			return strings.Join(obs, "; "), err
		}
		exitErr, ok := crashed.Exited(30 * time.Second)
		if !ok || exitErr == nil {
			crashed.Stop()
			return strings.Join(obs, "; "), fmt.Errorf("engine with %s abandon hook did not crash (exit %v)", name, exitErr)
		}
		if h.engine, err = h.startEngine(ctx, nil); err != nil {
			return strings.Join(obs, "; "), err
		}
		var st consumerState
		if err := waitUntil(ctx, 30*time.Second, func() (bool, error) {
			var err error
			st, err = h.consumer(ctx, name)
			return err == nil && st.redelivered == 0 && st.ackPending == 0 && st.pending == 0, err
		}); err != nil {
			return strings.Join(obs, "; "), fmt.Errorf("%s consumer did not drain: %+v %w", name, st, err)
		}
		obs = append(obs, fmt.Sprintf("%s: crashed after commit (%v), restarted, drained to stream seq %d", name, exitErr, st.ackFloor))
	}
	var offset int64
	if err := h.pool.QueryRow(ctx, `SELECT stream_seq FROM arb.signal_consumer_offsets WHERE consumer = 'history'`).Scan(&offset); err != nil {
		return strings.Join(obs, "; "), err
	}
	gaps, err := h.streamGaps(ctx)
	if err != nil || gaps != 0 {
		return strings.Join(obs, "; "), fmt.Errorf("stream gaps %d (%v), want 0", gaps, err)
	}
	// One stream message stores one event row. The exception is an epoch
	// marker: each restart claims a new epoch, and its marker closes the
	// open episodes of the older epoch, one withdrawal row each under the
	// marker's sequence and epoch (an epoch other than the episode's own).
	var dupes, closes int64
	if err := h.pool.QueryRow(ctx, `
		SELECT
		  count(*) FILTER (WHERE NOT is_close) - count(DISTINCT stream_seq) FILTER (WHERE NOT is_close),
		  count(*) FILTER (WHERE is_close)
		FROM (SELECT stream_seq, event_type = 'signal.withdraw.v1' AND split_part(episode_id, '.', 1) <> epoch AS is_close
		      FROM arb.signal_events) e`).Scan(&dupes, &closes); err != nil || dupes != 0 {
		return strings.Join(obs, "; "), fmt.Errorf("%d stream messages stored twice (%v)", dupes, err)
	}
	if _, err := h.activeSignals(ctx, "", 30*time.Second); err != nil {
		return strings.Join(obs, "; "), fmt.Errorf("signals not served after restart: %w", err)
	}
	obs = append(obs, fmt.Sprintf("history offset %d, no stream gap, one event row per stream message besides %d marker closes", offset, closes))
	return strings.Join(obs, "; "), nil
}

func (h *harness) redisRestart(ctx context.Context) (string, error) {
	before, err := h.activeSignals(ctx, "", 30*time.Second)
	if err != nil {
		return "", err
	}
	c, err := h.dial(ctx, "")
	if err != nil {
		return "", err
	}
	defer c.close()
	time.Sleep(300 * time.Millisecond)
	if err := h.composeCmd(ctx, "restart", "redis"); err != nil {
		return "", err
	}
	var after frame
	if err := waitUntil(ctx, 60*time.Second, func() (bool, error) {
		var code int
		var err error
		after, code, err = h.rest(ctx, "")
		return err == nil && code == 200 && after.Epoch != before.Epoch && len(after.Signals) > 0, err
	}); err != nil {
		return "", fmt.Errorf("REST did not recover on a new epoch: %w", err)
	}
	var replacement *frame
	if err := waitUntil(ctx, 30*time.Second, func() (bool, error) {
		for _, s := range c.snapshots() {
			if s.Epoch == after.Epoch {
				replacement = &s
				return true, nil
			}
		}
		_, _, _, _, _, err := c.view()
		return false, err
	}); err != nil {
		return "", fmt.Errorf("stream client got no replacement snapshot: %w", err)
	}
	_, _, _, _, violations, _ := c.view()
	if len(violations) > 0 {
		return "", fmt.Errorf("stream violations: %v", violations)
	}
	return fmt.Sprintf("epoch %s -> %s; REST serves %d refreshed signals; stream client got a replacement snapshot at cursor %d",
		before.Epoch, after.Epoch, len(after.Signals), replacement.Cursor), nil
}

func (h *harness) publishGaps(ctx context.Context) (n, lost int64, err error) {
	err = h.pool.QueryRow(ctx, `SELECT count(*), coalesce(sum(lost_count), 0) FROM arb.signal_history_gaps WHERE kind = 'publish'`).Scan(&n, &lost)
	return n, lost, err
}

// loseDelivery takes the next message of an engine's consumer and does not
// answer it. For the server and the engine this is a delivery that got lost:
// one counts it as delivered, the other never saw it.
func (h *harness) loseDelivery(ctx context.Context, name string) (seq uint64, err error) {
	cons, err := h.js.Consumer(ctx, signals.StreamName, name)
	if err != nil {
		return 0, err
	}
	msg, err := cons.Next(jetstream.FetchMaxWait(10 * time.Second))
	if err != nil {
		return 0, fmt.Errorf("take a message of %s: %w", name, err)
	}
	meta, err := msg.Metadata()
	if err != nil {
		return 0, err
	}
	return meta.Sequence.Stream, nil
}

func (h *harness) brokerOutage(ctx context.Context) (string, error) {
	// Far above the time that the scenario allows the consumers, so that a
	// redelivery after AckWait cannot pass for a recovery.
	h.engine.Stop()
	var err error
	if h.engine, err = h.startEngine(ctx, []string{"CONSUMER_ACK_WAIT=90s"}); err != nil {
		return "", err
	}
	f, err := h.activeSignals(ctx, "", 30*time.Second)
	if err != nil {
		return "", err
	}
	gapsBefore, _, err := h.publishGaps(ctx)
	if err != nil {
		return "", err
	}
	lostSeq := map[string]uint64{}
	for _, name := range []string{"history", "projection"} {
		if lostSeq[name], err = h.loseDelivery(ctx, name); err != nil {
			return "", err
		}
	}
	if err := h.composeCmd(ctx, "stop", "nats"); err != nil {
		return "", err
	}
	stopped := time.Now().UnixMilli()
	var lastExpiry int64
	for _, raw := range f.Signals {
		var s struct {
			ExpiresAtMS int64 `json:"expires_at_ms"`
		}
		_ = json.Unmarshal(raw, &s)
		lastExpiry = max(lastExpiry, s.ExpiresAtMS)
	}
	// Signals revised after the snapshot above expire a little later; the
	// bound is the stop time plus the topology freshness window.
	if err := waitUntil(ctx, 20*time.Second, func() (bool, error) {
		f, _, err := h.rest(ctx, "")
		return err == nil && len(f.Signals) == 0, err
	}); err != nil {
		_ = h.composeCmd(ctx, "start", "nats")
		return "", fmt.Errorf("signals still served during the outage: %w", err)
	}
	emptyAt := time.Now().UnixMilli()
	time.Sleep(time.Second)
	if err := h.composeCmd(ctx, "start", "nats"); err != nil {
		return "", err
	}
	back := time.Now()
	for name, seq := range lostSeq {
		var st consumerState
		if err := waitUntil(ctx, 15*time.Second, func() (bool, error) {
			var err error
			st, err = h.consumer(ctx, name)
			return err == nil && st.ackFloor > seq, err
		}); err != nil {
			return "", fmt.Errorf("%s does not go on after NATS returned: %+v, lost message %d: %w", name, st, seq, err)
		}
	}
	resumed := time.Since(back)
	var gaps, lost int64
	if err := waitUntil(ctx, 60*time.Second, func() (bool, error) {
		var err error
		gaps, lost, err = h.publishGaps(ctx)
		return err == nil && gaps > gapsBefore, err
	}); err != nil {
		return "", fmt.Errorf("no publish gap recorded: %w", err)
	}
	if _, err := h.activeSignals(ctx, "", 60*time.Second); err != nil {
		return "", fmt.Errorf("signals not served after NATS returned: %w", err)
	}
	return fmt.Sprintf("NATS stopped at %d; last served expiry %d; view empty at %d (%d ms after stop); %d publish gap(s), %d lost mutations; both consumers past their lost message %d ms after the restart; signals served again",
		stopped, lastExpiry, emptyAt, emptyAt-stopped, gaps-gapsBefore, lost, resumed.Milliseconds()), nil
}
