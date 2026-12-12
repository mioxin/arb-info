package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/engine"
)

func testSignal(episode string, revision int64) engine.Signal {
	return engine.Signal{
		EpisodeID: episode, Revision: revision, Status: "active",
		Mode: "synthetic", Strategy: "spot_spot_prefunded",
		ModelVersion: "prefunded-1", PresetVersion: "demo-preset-1", CatalogVersion: 1,
		NetProfitQuote: "1.798", ReturnDenominatorQuote: "100.1",
		Assumptions: []string{},
	}
}

func readFrame(t *testing.T, ctx context.Context, conn *websocket.Conn) map[string]any {
	t.Helper()
	typ, r, err := conn.Reader(ctx)
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("message type %v want text", typ)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return frame
}

func dialStream(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/stream", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func TestSnapshotAndChangeStreamFollowTheProjection(t *testing.T) {
	store := NewStore("view-1")
	server := httptest.NewServer(store.Handler())
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn := dialStream(t, server.URL)
	first := readFrame(t, ctx, conn)
	if first["type"] != "stream.snapshot.v1" || first["cursor"].(float64) != 0 {
		t.Fatalf("first frame %+v want empty snapshot at cursor 0", first)
	}
	if len(first["signals"].([]any)) != 0 {
		t.Fatalf("empty store must snapshot no signals: %+v", first)
	}

	upsert := engine.Upsert{
		Type: "signal.upsert.v1", Epoch: "engine-1",
		Signal: testSignal("binance-buy-bybit-sell-1020", 1),
	}
	cursor, err := store.Apply(upsert)
	if err != nil {
		t.Fatalf("apply upsert: %v", err)
	}
	if cursor != 1 {
		t.Fatalf("cursor %d want 1", cursor)
	}

	change := readFrame(t, ctx, conn)
	if change["type"] != "stream.change.v1" || change["cursor"].(float64) != 1 {
		t.Fatalf("change frame %+v", change)
	}
	inner := change["change"].(map[string]any)
	if inner["type"] != "signal.upsert.v1" {
		t.Fatalf("inner mutation %+v", inner)
	}
	signal := inner["signal"].(map[string]any)
	if signal["episode_id"] != "binance-buy-bybit-sell-1020" {
		t.Fatalf("signal %+v", signal)
	}
	if signal["net_profit_quote"] != "1.798" {
		t.Fatalf("net_profit_quote %v", signal["net_profit_quote"])
	}

	resp, err := http.Get(server.URL + "/v1/signals")
	if err != nil {
		t.Fatalf("rest get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var snap Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode rest snapshot: %v", err)
	}
	if snap.Cursor != 1 || len(snap.Signals) != 1 || snap.Signals[0].EpisodeID != "binance-buy-bybit-sell-1020" {
		t.Fatalf("rest snapshot cursor=%d signals=%+v", snap.Cursor, snap.Signals)
	}

	// A late client sees the current projection in its opening snapshot.
	late := dialStream(t, server.URL)
	lateSnap := readFrame(t, ctx, late)
	if lateSnap["cursor"].(float64) != 1 || len(lateSnap["signals"].([]any)) != 1 {
		t.Fatalf("late snapshot %+v", lateSnap)
	}

	wd := engine.Withdrawal{
		Type: "signal.withdraw.v1", Epoch: "engine-1",
		EpisodeID: "binance-buy-bybit-sell-1020", Revision: 2,
		WithdrawnAtMS: 1030, ExpiresAtMS: 1500, Reason: "no_opportunity",
	}
	if _, err := store.Apply(wd); err != nil {
		t.Fatalf("apply withdraw: %v", err)
	}
	afterWithdraw := readFrame(t, ctx, conn)
	innerW := afterWithdraw["change"].(map[string]any)
	if innerW["type"] != "signal.withdraw.v1" || innerW["reason"] != "no_opportunity" {
		t.Fatalf("withdraw change %+v", innerW)
	}
	if afterWithdraw["cursor"].(float64) != 2 {
		t.Fatalf("withdraw cursor %v", afterWithdraw["cursor"])
	}

	resp2, err := http.Get(server.URL + "/v1/signals")
	if err != nil {
		t.Fatalf("rest get 2: %v", err)
	}
	defer resp2.Body.Close()
	var snap2 Snapshot
	if err := json.NewDecoder(resp2.Body).Decode(&snap2); err != nil {
		t.Fatalf("decode rest snapshot 2: %v", err)
	}
	if snap2.Cursor != 2 || len(snap2.Signals) != 0 {
		t.Fatalf("withdrawn signal must leave the view: cursor=%d signals=%+v", snap2.Cursor, snap2.Signals)
	}
}

func TestSignalsAreSortedByEpisodeId(t *testing.T) {
	store := NewStore("view-1")
	server := httptest.NewServer(store.Handler())
	defer server.Close()
	for _, id := range []string{"z-ep", "a-ep", "m-ep"} {
		if _, err := store.Apply(engine.Upsert{Type: "signal.upsert.v1", Signal: testSignal(id, 1)}); err != nil {
			t.Fatalf("apply %s: %v", id, err)
		}
	}
	resp, err := http.Get(server.URL + "/v1/signals")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	var snap Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []string{"a-ep", "m-ep", "z-ep"}
	for i, s := range snap.Signals {
		if s.EpisodeID != want[i] {
			t.Fatalf("signal %d is %q want %q", i, s.EpisodeID, want[i])
		}
	}
}
