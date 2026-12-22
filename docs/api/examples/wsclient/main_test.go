package main

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestCursorAndEpochRules(t *testing.T) {
	future := time.Now().Add(time.Hour).UnixMilli()
	sig := func(id string, rev int64) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"episode_id": id, "revision": rev, "expires_at_ms": future, "net_profit_quote": "1"})
		return b
	}
	upsert := func(cursor int64, epoch, id string, rev int64) frame {
		m, _ := json.Marshal(map[string]any{"type": "signal.upsert.v1", "signal": sig(id, rev)})
		return frame{Type: "stream.change.v1", Epoch: epoch, Cursor: cursor, Change: m}
	}
	c := &client{}
	if err := c.apply(upsert(1, "e1", "a", 1)); !errors.Is(err, errResnapshot) {
		t.Fatalf("change before snapshot: %v", err)
	}
	if err := c.apply(frame{Type: "stream.snapshot.v1", Epoch: "e1", Cursor: 5, Signals: []json.RawMessage{sig("a", 1)}}); err != nil {
		t.Fatal(err)
	}
	if err := c.apply(upsert(5, "e1", "b", 1)); err != nil || len(c.signals) != 1 {
		t.Fatalf("a repeated cursor must be ignored: %v %v", err, c.signals)
	}
	if err := c.apply(upsert(6, "e1", "b", 1)); err != nil || c.cursor != 6 || len(c.signals) != 2 {
		t.Fatalf("next cursor: %v cursor %d %v", err, c.cursor, c.signals)
	}
	w, _ := json.Marshal(map[string]any{"type": "signal.withdraw.v1", "episode_id": "a", "revision": 2})
	if err := c.apply(frame{Type: "stream.change.v1", Epoch: "e1", Cursor: 7, Change: w}); err != nil || len(c.signals) != 1 {
		t.Fatalf("withdraw: %v %v", err, c.signals)
	}
	if err := c.apply(upsert(9, "e1", "c", 1)); !errors.Is(err, errResnapshot) {
		t.Fatalf("a skipped cursor must resnapshot: %v", err)
	}
	if err := c.apply(upsert(8, "e2", "c", 1)); !errors.Is(err, errResnapshot) {
		t.Fatalf("another epoch must resnapshot: %v", err)
	}
}

func TestBackoffIsBoundedAndJittered(t *testing.T) {
	for n := range 20 {
		if d := backoff(n); d < 100*time.Millisecond || d > 30*time.Second+100*time.Millisecond {
			t.Fatalf("backoff(%d) = %s", n, d)
		}
	}
}
