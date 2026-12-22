package api

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/api/apidb"
	"github.com/mioxin/arb-info/internal/topology"
)

func TestCursorRoundTripAndRejections(t *testing.T) {
	c := historyCursor{RecordedAt: time.UnixMicro(1_780_000_000_123_456).UTC(), EpisodeID: "1.synthetic_BTC.p.100.a-b.7", Revision: 42}
	token := c.encode()
	got, err := decodeCursor(token)
	if err != nil || got != c {
		t.Fatalf("decode(encode(%+v)) = %+v, %v", c, got, err)
	}
	for name, bad := range map[string]string{
		"empty":          "",
		"padded":         token + "=",
		"standard alpha": strings.NewReplacer("-", "+", "_", "/").Replace(token) + "+/",
		"truncated":      token[:len(token)-2],
		"too long":       strings.Repeat("A", maxCursorToken+4),
		"not base64":     "!!!!",
		"wrong version":  historyCursor{RecordedAt: c.RecordedAt, EpisodeID: "x", Revision: 1}.encodeVersion(2),
	} {
		if _, err := decodeCursor(bad); err == nil {
			t.Errorf("%s: %q accepted", name, bad)
		}
	}
	// Every single-character edit of the token is refused: the checksum or
	// the strict encoding catches it.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for i := range token {
		for _, r := range alphabet {
			if byte(r) == token[i] {
				continue
			}
			edited := token[:i] + string(r) + token[i+1:]
			if _, err := decodeCursor(edited); err == nil {
				t.Fatalf("edited token %q (position %d) accepted", edited, i)
			}
		}
	}
	for name, bad := range map[string]historyCursor{
		"zero time":     {RecordedAt: time.UnixMicro(0), EpisodeID: "x", Revision: 1},
		"zero revision": {RecordedAt: c.RecordedAt, EpisodeID: "x", Revision: 0},
		"big revision":  {RecordedAt: c.RecordedAt, EpisodeID: "x", Revision: 1 << 53},
		"no episode":    {RecordedAt: c.RecordedAt, Revision: 1},
		"NUL episode":   {RecordedAt: c.RecordedAt, EpisodeID: "a\x00b", Revision: 1},
		"long episode":  {RecordedAt: c.RecordedAt, EpisodeID: strings.Repeat("e", maxCursorEpisode+1), Revision: 1},
	} {
		if _, err := decodeCursor(bad.encode()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// encodeVersion is encode with another version byte and a valid checksum.
func (c historyCursor) encodeVersion(v byte) string {
	b, _ := cursorEncoding.DecodeString(c.encode())
	b[0] = v
	binary.BigEndian.PutUint32(b[len(b)-4:], crc32.ChecksumIEEE(b[:len(b)-4]))
	return cursorEncoding.EncodeToString(b)
}

func FuzzDecodeCursor(f *testing.F) {
	f.Add(historyCursor{RecordedAt: time.UnixMicro(1), EpisodeID: "e", Revision: 1}.encode())
	f.Add("")
	f.Add("AAAA")
	f.Fuzz(func(t *testing.T, token string) {
		c, err := decodeCursor(token)
		if err != nil {
			return
		}
		// Only canonical tokens decode: re-encoding gives the same token.
		if again := c.encode(); again != token {
			t.Fatalf("token %q decodes to %+v, which encodes to %q", token, c, again)
		}
	})
}

func TestHistoryParams(t *testing.T) {
	token := historyCursor{RecordedAt: time.UnixMicro(1_000_000).UTC(), EpisodeID: "e1", Revision: 3}.encode()
	p, limit, msg := historyParams(url.Values{
		"after": {token}, "limit": {"100"}, "preset_version": {"demo-preset-1"}, "requested_quote": {"100.00"},
		"asset_id": {"synthetic:BTC"}, "from_ms": {"1000"}, "to_ms": {"2000"},
	})
	if msg != "" || limit != 100 {
		t.Fatalf("valid query: %q, limit %d", msg, limit)
	}
	want := apidb.ListHistoryParams{
		PresetVersion:  pgtype.Text{String: "demo-preset-1", Valid: true},
		RequestedQuote: pgtype.Text{String: "100", Valid: true},
		Partition:      pgtype.Text{String: "synthetic_BTC", Valid: true},
		FromAt:         pgtype.Timestamptz{Time: time.UnixMilli(1000).UTC(), Valid: true},
		ToAt:           pgtype.Timestamptz{Time: time.UnixMilli(2001).UTC(), Valid: true},
		AfterAt:        pgtype.Timestamptz{Time: time.UnixMicro(1_000_000).UTC(), Valid: true},
		AfterEpisode:   pgtype.Text{String: "e1", Valid: true},
		AfterRevision:  pgtype.Int8{Int64: 3, Valid: true},
	}
	if p != want {
		t.Fatalf("params %+v, want %+v", p, want)
	}
	if p, limit, msg := historyParams(url.Values{"preset_version": {""}}); msg != "" || limit != defaultHistoryLimit || p != (apidb.ListHistoryParams{}) {
		t.Fatalf("empty query: %+v %d %q", p, limit, msg)
	}
	for name, q := range map[string]url.Values{
		"limit 0":        {"limit": {"0"}},
		"limit 101":      {"limit": {"101"}},
		"limit text":     {"limit": {"ten"}},
		"repeated":       {"preset_version": {"a", "b"}},
		"bad size":       {"requested_quote": {"-1"}},
		"bad from":       {"from_ms": {"-5"}},
		"huge to":        {"to_ms": {"9007199254740992"}},
		"inverted range": {"from_ms": {"10"}, "to_ms": {"9"}},
		"bad token":      {"after": {"not-a-token"}},
		"long preset":    {"preset_version": {strings.Repeat("p", maxFilterLength+1)}},
	} {
		if _, _, msg := historyParams(q); msg == "" {
			t.Errorf("%s: accepted", name)
		}
	}
}

type fakeHistory struct {
	rows []apidb.ListHistoryRow
	got  apidb.ListHistoryParams
	err  error
}

func (f *fakeHistory) ListHistory(_ context.Context, p apidb.ListHistoryParams) ([]apidb.ListHistoryRow, error) {
	f.got = p
	n := min(len(f.rows), int(p.RowLimit))
	return f.rows[:n], f.err
}

func TestHistoryPagesAndErrors(t *testing.T) {
	at := time.UnixMicro(5_000_000).UTC()
	store := &fakeHistory{}
	for i := range 3 {
		store.rows = append(store.rows, apidb.ListHistoryRow{
			EpisodeID: "e", Revision: int64(3 - i), RecordedAt: pgtype.Timestamptz{Time: at, Valid: true},
			Payload: []byte(`{"type":"signal.withdraw.v1","n":` + string(rune('0'+i)) + `}`),
		})
	}
	h := NewHistory(store, nil)
	get := func(query string) (*httptest.ResponseRecorder, historyPage) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/history?"+query, nil))
		var page historyPage
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return w, page
	}
	w, page := get("limit=2")
	if w.Code != http.StatusOK || len(page.Changes) != 2 || page.Next == nil || store.got.RowLimit != 3 {
		t.Fatalf("first page: %d %s (row limit %d)", w.Code, w.Body, store.got.RowLimit)
	}
	firstNext := *page.Next
	c, err := decodeCursor(firstNext)
	if err != nil || c != (historyCursor{RecordedAt: at, EpisodeID: "e", Revision: 2}) {
		t.Fatalf("next token %+v, %v", c, err)
	}
	if w, page = get("limit=3"); w.Code != http.StatusOK || len(page.Changes) != 3 || page.Next != nil {
		t.Fatalf("last page: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"next":null`) {
		t.Fatalf("last page must carry next: null: %s", w.Body)
	}
	tampered := []byte(firstNext)
	tampered[3] ^= 1
	if w, _ = get("after=" + string(tampered)); w.Code != http.StatusBadRequest {
		t.Fatalf("tampered token: %d", w.Code)
	}
	store.err = errors.New("connection refused")
	if w, _ = get(""); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" ||
		strings.Contains(w.Body.String(), "refused") {
		t.Fatalf("store failure: %d %v %s", w.Code, w.Header(), w.Body)
	}
}

func TestCatalog(t *testing.T) {
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewCatalog(topo)
	if err != nil {
		t.Fatal(err)
	}
	read := func(h http.Handler, v any) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("status %d, headers %v", w.Code, w.Header())
		}
		if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
			t.Fatal(err)
		}
	}
	var presets []presetJSON
	read(c.Presets(), &presets)
	if len(presets) != 2 || presets[0].PresetVersion != "demo-preset-1" || presets[0].QuoteAssetID != "synthetic:USDT" ||
		strings.Join(presets[0].QuoteBudgets, ",") != "100,1000" || presets[1].FeeSource == "" || presets[1].ReviewedOn != "2026-12-21" {
		t.Fatalf("presets %+v", presets)
	}
	var markets marketsJSON
	read(c.Markets(), &markets)
	if markets.CatalogVersion != 1 || len(markets.Markets) != 2 {
		t.Fatalf("markets %+v", markets)
	}
	for _, m := range markets.Markets {
		if m.Mode != "synthetic" || m.Admitted || m.Instrument != "BTC/USDT" || m.QuoteAssetID != "synthetic:USDT" {
			t.Fatalf("market %+v", m)
		}
	}
	topo.Mode = "live"
	if c, err = NewCatalog(topo); err != nil {
		t.Fatal(err)
	}
	read(c.Markets(), &markets)
	if m := markets.Markets[0]; m.Mode != "live" || !m.Admitted {
		t.Fatalf("live market %+v", m)
	}
}

func TestClock(t *testing.T) {
	w := httptest.NewRecorder()
	Clock(func() int64 { return 1234 }).ServeHTTP(w, httptest.NewRequest("GET", "/v1/clock", nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"now_ms":1234}` {
		t.Fatalf("clock: %d %s", w.Code, w.Body)
	}
}
