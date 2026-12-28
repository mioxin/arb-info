package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/projection"
)

const (
	viewA = "demo-preset-1|100"
	viewB = "demo-preset-1|1000"
)

func testSignal(episode string, revision int64, size string, expires int64) engine.Signal {
	return engine.Signal{
		EpisodeID: episode, Revision: revision, Status: "active",
		Mode: "synthetic", Strategy: "spot_spot_prefunded",
		ModelVersion: "prefunded-1", PresetVersion: "demo-preset-1", CatalogVersion: 1,
		RequestedQuote: size, ExpiresAtMS: expires,
		NetProfitQuote: "1.798", ReturnDenominatorQuote: "100.1",
		Assumptions: []string{},
	}
}

func upsert(id string, rev int64, size string, expires int64) engine.Mutation {
	return engine.Upsert{Type: "signal.upsert.v1", Epoch: "engine-1", Signal: testSignal(id, rev, size, expires)}
}

func withdraw(id string, rev int64) engine.Mutation {
	return engine.Withdrawal{
		Type: "signal.withdraw.v1", Epoch: "engine-1", EpisodeID: id, Revision: rev,
		WithdrawnAtMS: 1030, ExpiresAtMS: 1500, Reason: "no_opportunity",
	}
}

func resolver(preset, size string) (string, error) {
	if preset == "" {
		preset = "demo-preset-1"
	}
	if size == "" {
		size = "100"
	}
	view, err := projection.ViewKey(preset, size)
	if err != nil || (view != viewA && view != viewB) {
		return "", errors.New("unknown preset or size")
	}
	return view, nil
}

type stand struct {
	store  *projection.Memory
	mirror *projection.Mirror
	server *httptest.Server
	now    atomic.Int64
}

func newStand(t *testing.T, buffer int) *stand {
	t.Helper()
	s := &stand{store: projection.NewMemory("view-epoch-1", 100)}
	s.now.Store(1000)
	clock := func() int64 { return s.now.Load() }
	s.mirror = projection.NewMirror(s.store, projection.MirrorConfig{
		Block: 50 * time.Millisecond, Retry: 10 * time.Millisecond, SubscriberBuffer: buffer, Now: clock,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.mirror.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, s.mirror.Ready)
	s.server = httptest.NewServer(NewServer(s.mirror, resolver, clock).Handler())
	t.Cleanup(s.server.Close)
	return s
}

func (s *stand) apply(t *testing.T, muts ...engine.Mutation) {
	t.Helper()
	for _, m := range muts {
		pm, err := projection.FromEngine(m)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if _, err := s.store.Apply(context.Background(), pm); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type frame struct {
	Type    string            `json:"type"`
	Epoch   string            `json:"epoch"`
	Cursor  int64             `json:"cursor"`
	Signals []json.RawMessage `json:"signals"`
	Change  struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
		Signal struct {
			EpisodeID string `json:"episode_id"`
		} `json:"signal"`
	} `json:"change"`
}

func readFrame(t *testing.T, ctx context.Context, conn *websocket.Conn) frame {
	t.Helper()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var f frame
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return f
}

func dial(t *testing.T, url, query string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/stream"+query, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func getSnapshot(t *testing.T, url, query string) (frame, int) {
	t.Helper()
	resp, err := http.Get(url + "/v1/signals" + query)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var f frame
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
	}
	return f, resp.StatusCode
}

func TestViewsHaveTheirOwnListsAndCursors(t *testing.T) {
	s := newStand(t, 64)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	a := dial(t, s.server.URL, "")
	b := dial(t, s.server.URL, "?preset_version=demo-preset-1&requested_quote=1000.0")
	if f := readFrame(t, ctx, a); f.Type != "stream.snapshot.v1" || f.Cursor != 0 || len(f.Signals) != 0 {
		t.Fatalf("view A opening snapshot %+v", f)
	}
	if f := readFrame(t, ctx, b); f.Type != "stream.snapshot.v1" || f.Cursor != 0 {
		t.Fatalf("view B opening snapshot %+v", f)
	}

	s.apply(t, upsert("a1", 1, "100", 5000), upsert("b1", 1, "1000", 5000), upsert("a1", 2, "100.0", 5000), withdraw("a1", 3))

	for i, want := range []struct {
		cursor int64
		typ    string
	}{{1, "signal.upsert.v1"}, {2, "signal.upsert.v1"}, {3, "signal.withdraw.v1"}} {
		f := readFrame(t, ctx, a)
		if f.Type != "stream.change.v1" || f.Epoch != "view-epoch-1" || f.Cursor != want.cursor || f.Change.Type != want.typ {
			t.Fatalf("view A change %d = %+v", i, f)
		}
	}
	if f := readFrame(t, ctx, b); f.Cursor != 1 || f.Change.Signal.EpisodeID != "b1" {
		t.Fatalf("view B change = %+v", f)
	}

	waitFor(t, func() bool { f, _ := getSnapshot(t, s.server.URL, ""); return f.Cursor == 3 })
	if f, _ := getSnapshot(t, s.server.URL, ""); len(f.Signals) != 0 {
		t.Fatalf("view A after withdrawal = %+v", f)
	}
	if f, _ := getSnapshot(t, s.server.URL, "?requested_quote=1000"); f.Cursor != 1 || len(f.Signals) != 1 {
		t.Fatalf("view B snapshot = %+v", f)
	}
}

func TestUnknownPresetOrSizeIsRejected(t *testing.T) {
	s := newStand(t, 8)
	for _, q := range []string{"?requested_quote=250", "?preset_version=other", "?requested_quote=abc"} {
		if _, code := getSnapshot(t, s.server.URL, q); code != http.StatusBadRequest {
			t.Fatalf("GET %s status %d want 400", q, code)
		}
		resp, err := http.Get(s.server.URL + "/v1/stream" + q)
		if err != nil {
			t.Fatalf("stream %s: %v", q, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("stream %s status %d want 400", q, resp.StatusCode)
		}
	}
}

func TestExpiredSignalsAreNotServed(t *testing.T) {
	s := newStand(t, 8)
	s.apply(t, upsert("a1", 1, "100", 1500), upsert("a2", 1, "100", 9000))
	waitFor(t, func() bool { f, _ := getSnapshot(t, s.server.URL, ""); return f.Cursor == 2 })
	if f, _ := getSnapshot(t, s.server.URL, ""); len(f.Signals) != 2 {
		t.Fatalf("before expiry: %d signals", len(f.Signals))
	}
	s.now.Store(1500) // expiry is inclusive
	if f, _ := getSnapshot(t, s.server.URL, ""); len(f.Signals) != 2 {
		t.Fatalf("at expiry: %d signals", len(f.Signals))
	}
	s.now.Store(1501)
	if f, _ := getSnapshot(t, s.server.URL, ""); len(f.Signals) != 1 {
		t.Fatalf("after expiry: %d signals", len(f.Signals))
	}
}

func TestNotReadyMirrorRefusesRequests(t *testing.T) {
	mirror := projection.NewMirror(projection.NewMemory("e", 10), projection.MirrorConfig{SubscriberBuffer: 1})
	server := httptest.NewServer(NewServer(mirror, resolver, func() int64 { return 0 }).Handler())
	defer server.Close()
	if _, code := getSnapshot(t, server.URL, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d want 503", code)
	}
}

// checkClosed compares the counted ends of streams: one for reason, none
// for the others.
func checkClosed(t *testing.T, srv *Server, reason string) {
	t.Helper()
	for _, r := range []string{closedRevoked, closedSlow, closedUnverifiable} {
		want := 0.0
		if r == reason {
			want = 1
		}
		if got := testutil.ToFloat64(srv.closed.WithLabelValues(r)); got != want {
			t.Errorf("%v streams counted as %s, want %v", got, r, want)
		}
	}
}

// A stream whose request context is cancelled with a closing cause ends
// with that cause's close frame: this is how access revocation reaches an
// open stream.
func TestCancelledStreamClosesWithCause(t *testing.T) {
	t.Run("revoked", func(t *testing.T) { testClosesWithCause(t, access.CloseRevoked, closedRevoked) })
	t.Run("unverifiable", func(t *testing.T) { testClosesWithCause(t, access.CloseUnverifiable, closedUnverifiable) })
}

func testClosesWithCause(t *testing.T, code int, reason string) {
	s := newStand(t, 16)
	cancels := make(chan context.CancelCauseFunc, 1)
	srv := NewServer(s.mirror, resolver, func() int64 { return s.now.Load() })
	inner := srv.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		cancels <- cancel
		inner.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)

	conn := dial(t, server.URL, "")
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if f := readFrame(t, ctx, conn); f.Type != "stream.snapshot.v1" {
		t.Fatalf("first frame %q", f.Type)
	}
	(<-cancels)(&access.StreamClosed{Code: code, Reason: reason})
	_, _, err := conn.Read(ctx)
	if got := websocket.CloseStatus(err); int(got) != code {
		t.Fatalf("close status %d (%v), want %d", got, err, code)
	}
	checkClosed(t, srv, reason)
}

// fullFeed hands out a subscription that has already overflowed its buffer.
type fullFeed struct {
	*projection.Mirror
	sub *projection.Subscription
}

func (f fullFeed) Subscribe(string, func() int64) (*projection.Subscription, bool) {
	return f.sub, true
}

// A stream that fell behind its buffer ends with a policy violation and
// counts as slow.
func TestSlowStreamIsClosedAndCounted(t *testing.T) {
	s := newStand(t, 2)
	clock := func() int64 { return s.now.Load() }
	sub, ok := s.mirror.Subscribe(viewA, clock)
	if !ok {
		t.Fatal("mirror is not ready")
	}
	s.apply(t, upsert("q1", 1, "100", 5000), upsert("q2", 1, "100", 5000), upsert("q3", 1, "100", 5000))
	waitFor(t, func() bool { f, _ := getSnapshot(t, s.server.URL, ""); return f.Cursor == 3 })

	srv := NewServer(fullFeed{s.mirror, sub}, resolver, clock)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	conn := dial(t, server.URL, "")
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	for {
		_, _, err := conn.Read(ctx)
		if err == nil {
			continue // queued before the overflow
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
			t.Fatalf("close status %d (%v), want %d", got, err, websocket.StatusPolicyViolation)
		}
		break
	}
	checkClosed(t, srv, closedSlow)
}

// Frames already queued when access is revoked do not cost the close
// frame: the stream ends with the cause's code, never a bare drop.
func TestRevokedStreamWithQueuedFramesClosesWithCause(t *testing.T) {
	s := newStand(t, 16)
	cancels := make(chan context.CancelCauseFunc, 1)
	inner := NewServer(s.mirror, resolver, func() int64 { return s.now.Load() }).Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		cancels <- cancel
		inner.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)

	conn := dial(t, server.URL, "")
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if f := readFrame(t, ctx, conn); f.Type != "stream.snapshot.v1" {
		t.Fatalf("first frame %q", f.Type)
	}
	s.apply(t, upsert("q1", 1, "100", 5000), upsert("q2", 1, "100", 5000), upsert("q3", 1, "100", 5000))
	(<-cancels)(&access.StreamClosed{Code: access.CloseRevoked, Reason: "access revoked"})
	for {
		_, _, err := conn.Read(ctx)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != 4401 {
			t.Fatalf("close status %d (%v), want 4401", got, err)
		}
		return
	}
}
