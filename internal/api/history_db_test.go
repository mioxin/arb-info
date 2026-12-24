package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/api/apidb"
)

// historyPool connects to ARB_TEST_API_DSN, a disposable migrated
// database, with the production log pool settings. The API only reads the
// history, so the rows are written through the second pool, the superuser's.
// They use a fresh run prefix and are deleted afterwards, so other tests'
// rows do not matter.
func historyPool(t *testing.T) (pool, admin *pgxpool.Pool, run string) {
	t.Helper()
	dsn, adminDSN := os.Getenv("ARB_TEST_API_DSN"), os.Getenv("ARB_TEST_POSTGRES_ADMIN_DSN")
	if dsn == "" || adminDSN == "" {
		t.Skip("ARB_TEST_API_DSN and ARB_TEST_POSTGRES_ADMIN_DSN not set")
	}
	base, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if pool, err = pgxpool.NewWithConfig(context.Background(), LogPoolConfig(base)); err != nil {
		t.Fatal(err)
	}
	if admin, err = pgxpool.New(context.Background(), adminDSN); err != nil {
		t.Fatal(err)
	}
	run = "t" + strings.ToLower(rand.Text()[:10])
	t.Cleanup(func() {
		ctx := context.Background()
		for _, table := range []string{"arb.signal_events", "arb.signal_episodes"} {
			if _, err := admin.Exec(ctx, "DELETE FROM "+table+" WHERE episode_id LIKE $1", run+".%"); err != nil {
				t.Errorf("cleanup %s: %v", table, err)
			}
		}
		admin.Close()
		pool.Close()
	})
	return pool, admin, run
}

// insertEpisodes adds count episodes of one view, each with revisions
// events recorded at base + i ms (revision r of episode i at base + i ms +
// r µs).
func insertEpisodes(t *testing.T, admin *pgxpool.Pool, prefix, preset string, count, revisions int, base time.Time) {
	t.Helper()
	_, err := admin.Exec(t.Context(), `
		INSERT INTO arb.signal_episodes (episode_id, partition, preset_version, requested_quote, last_revision, expires_at_ms)
		SELECT $1 || '.' || lpad(i::text, 6, '0'), 'synthetic_BTC', $2, '100', $3, 0
		FROM generate_series(1, $4::int) AS i`, prefix, preset, revisions, count)
	if err != nil {
		t.Fatal(err)
	}
	_, err = admin.Exec(t.Context(), `
		INSERT INTO arb.signal_events (episode_id, revision, event_type, epoch, partition, stream_seq, event_time_ms, payload, recorded_at)
		SELECT e, r, 'signal.withdraw.v1', '1', 'synthetic_BTC', 1, 0,
		       jsonb_build_object('type', 'signal.withdraw.v1', 'episode_id', e, 'revision', r),
		       $4::timestamptz + i * interval '1 millisecond' + r * interval '1 microsecond'
		FROM generate_series(1, $2::int) AS i,
		     LATERAL (SELECT $1 || '.' || lpad(i::text, 6, '0') AS e) AS ep,
		     generate_series(1, $3::int) AS r`, prefix, count, revisions, base)
	if err != nil {
		t.Fatal(err)
	}
}

type change struct {
	EpisodeID string `json:"episode_id"`
	Revision  int64  `json:"revision"`
}

func readPage(t *testing.T, h http.Handler, q url.Values) ([]change, *string, int) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/history?"+q.Encode(), nil))
	if w.Code != http.StatusOK {
		return nil, nil, w.Code
	}
	var page struct {
		Changes []change `json:"changes"`
		Next    *string  `json:"next"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page.Changes, page.Next, w.Code
}

// TestHistoryPagingUnderConcurrentInserts pages through one view while
// newer changes are inserted between pages: every change present at the
// first page is returned exactly once, newest first, and the inserted ones
// (which sort before the first page) never show up behind the token
// (single writer here; with concurrent writers only "never twice" holds).
func TestHistoryPagingUnderConcurrentInserts(t *testing.T) {
	pool, admin, run := historyPool(t)
	h := NewHistory(apidb.New(pool), nil)
	preset := run + "-page"
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	insertEpisodes(t, admin, run+".a", preset, 10, 3, base)
	// Two changes recorded at the same instant are ordered by episode ID.
	if _, err := admin.Exec(t.Context(), `UPDATE arb.signal_events SET recorded_at = $2
		WHERE episode_id IN ($1 || '.a.000004', $1 || '.a.000005') AND revision = 2`, run, base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	q := url.Values{"preset_version": {preset}, "requested_quote": {"100.0"}, "limit": {"7"}}
	seen := map[change]int{}
	var order []change
	for page := 0; ; page++ {
		changes, next, code := readPage(t, h, q)
		if code != http.StatusOK {
			t.Fatalf("page %d: status %d", page, code)
		}
		for _, c := range changes {
			seen[c]++
			order = append(order, c)
		}
		if next == nil {
			break
		}
		// A newer change of a known and of a new episode, between pages.
		insertEpisodes(t, admin, fmt.Sprintf("%s.n%02d", run, page), preset, 1, 1, time.Now().UTC())
		if _, err := admin.Exec(t.Context(), `
			INSERT INTO arb.signal_events (episode_id, revision, event_type, epoch, partition, stream_seq, event_time_ms, payload)
			VALUES ($1, $2::bigint, 'signal.withdraw.v1', '1', 'synthetic_BTC', 1, 0,
			        jsonb_build_object('type', 'signal.withdraw.v1', 'episode_id', $1::text, 'revision', $2::bigint))`,
			run+".a.000001", 10+page); err != nil {
			t.Fatal(err)
		}
		q.Set("after", *next)
	}
	if len(order) != 30 || len(seen) != 30 {
		t.Fatalf("paged %d changes (%d distinct), want the 30 present at the first page: %v", len(order), len(seen), order)
	}
	for c, n := range seen {
		if n != 1 || !strings.HasPrefix(c.EpisodeID, run+".a.") || c.Revision > 3 {
			t.Fatalf("change %+v returned %d times", c, n)
		}
	}
	// The two changes moved to base + 1 min are the newest, the higher
	// episode ID first.
	if order[0] != (change{run + ".a.000005", 2}) || order[1] != (change{run + ".a.000004", 2}) ||
		order[2] != (change{run + ".a.000010", 3}) {
		t.Fatalf("order starts %v", order[:3])
	}
	// A fresh first page shows the inserted changes first.
	q.Del("after")
	changes, _, _ := readPage(t, h, q)
	if !strings.HasPrefix(changes[0].EpisodeID, run+".n") && changes[0].EpisodeID != run+".a.000001" {
		t.Fatalf("a fresh page starts with %v", changes[0])
	}
	// Time bounds are inclusive milliseconds of the recorded time.
	from := base.Add(2 * time.Millisecond).UnixMilli()
	tq := url.Values{"preset_version": {preset}, "from_ms": {fmt.Sprint(from)}, "to_ms": {fmt.Sprint(from + 1)}, "limit": {"100"}}
	changes, next, _ := readPage(t, h, tq)
	if len(changes) != 6 || next != nil {
		t.Fatalf("two milliseconds of three revisions: %v", changes)
	}
	// An asset filter maps to its partition: the run's asset matches every
	// change of the view, another asset none.
	all, _, _ := readPage(t, h, url.Values{"preset_version": {preset}, "limit": {"100"}})
	btc, _, _ := readPage(t, h, url.Values{"preset_version": {preset}, "asset_id": {"synthetic:BTC"}, "limit": {"100"}})
	if len(btc) < 30 || len(btc) != len(all) {
		t.Fatalf("asset synthetic:BTC matched %d of the view's %d changes", len(btc), len(all))
	}
	for _, c := range btc {
		if !strings.HasPrefix(c.EpisodeID, run+".") {
			t.Fatalf("asset filter returned another run's change %+v", c)
		}
	}
	if changes, _, _ := readPage(t, h, url.Values{"preset_version": {preset}, "asset_id": {"synthetic:ETH"}}); len(changes) != 0 {
		t.Fatalf("another asset's partition matched: %v", changes)
	}
	if _, _, code := readPage(t, h, url.Values{"after": {"AQ"}}); code != http.StatusBadRequest {
		t.Fatalf("tampered token: %d", code)
	}
}

// captured records ListHistory's statement instead of running it.
type captured struct {
	apidb.DBTX
	sql  string
	args []any
}

var errCaptured = errors.New("captured")

func (c *captured) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.sql, c.args = sql, args
	return nil, errCaptured
}

// maxScannedRows is the bound a page may scan.
const maxScannedRows = 5000

type planStats struct {
	scanned   int64
	relations map[string]string // relation -> index or node type
	hit, read int64
	raw       string
}

func explain(t *testing.T, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sql string, args []any) planStats {
	t.Helper()
	var raw []byte
	if err := q.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var doc []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		t.Fatalf("plan %s: %v", raw, err)
	}
	st := planStats{relations: map[string]string{}, raw: string(raw)}
	num := func(n map[string]any, k string) int64 { f, _ := n[k].(float64); return int64(f) }
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		if rel, ok := n["Relation Name"].(string); ok {
			loops := num(n, "Actual Loops")
			st.scanned += (num(n, "Actual Rows") + num(n, "Rows Removed by Filter") + num(n, "Rows Removed by Index Recheck")) * loops
			how, _ := n["Index Name"].(string)
			if how == "" {
				how, _ = n["Node Type"].(string)
			}
			st.relations[rel] = how
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			walk(c.(map[string]any))
		}
	}
	walk(doc[0].Plan)
	st.hit, st.read = num(doc[0].Plan, "Shared Hit Blocks"), num(doc[0].Plan, "Shared Read Blocks")
	return st
}

// TestHistoryRareViewPlan checks the plan of a page filtered by a view
// that 1 episode in 10,001 belongs to. Walking signal_events_recorded_at
// would scan every other view's events; the page must stay under the
// bound, which it does by starting from the view's episodes. The plan
// without signal_episodes_view is recorded too, as the measured reason
// for that index.
func TestHistoryRareViewPlan(t *testing.T) {
	pool, admin, run := historyPool(t)
	base := time.Now().Add(-2 * time.Hour).UTC()
	insertEpisodes(t, admin, run+".c", run+"-common", 10_000, 1, base)
	insertEpisodes(t, admin, run+".r", run+"-rare", 1, 3, base)

	if _, err := admin.Exec(t.Context(), "ANALYZE arb.signal_episodes, arb.signal_events"); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := pool.QueryRow(t.Context(), "SHOW plan_cache_mode").Scan(&mode); err != nil || mode != "force_custom_plan" {
		t.Fatalf("log pool plan_cache_mode %q, %v", mode, err)
	}

	statement := func(q url.Values) *captured {
		t.Helper()
		p, limit, msg := historyParams(q)
		if msg != "" {
			t.Fatal(msg)
		}
		p.RowLimit = int32(limit + 1)
		c := &captured{}
		if _, err := apidb.New(c).ListHistory(t.Context(), p); !errors.Is(err, errCaptured) {
			t.Fatal(err)
		}
		return c
	}

	rare := statement(url.Values{"preset_version": {run + "-rare"}, "requested_quote": {"100"}, "limit": {"50"}})
	st := explain(t, pool, rare.sql, rare.args)
	t.Logf("rare view, 1 of 10,001 episodes: scanned %d rows, shared buffers hit %d read %d, access %v", st.scanned, st.hit, st.read, st.relations)
	t.Logf("rare view plan: %s", st.raw)
	if st.scanned > maxScannedRows || st.relations["signal_episodes"] != "signal_episodes_view" {
		t.Fatalf("rare-view page scanned %d rows (bound %d) via %v; want the episodes-first plan", st.scanned, maxScannedRows, st.relations)
	}

	common := statement(url.Values{"preset_version": {run + "-common"}, "limit": {"50"}})
	st = explain(t, pool, common.sql, common.args)
	t.Logf("common view: scanned %d rows, shared buffers hit %d read %d, access %v", st.scanned, st.hit, st.read, st.relations)
	if st.scanned > maxScannedRows || st.relations["signal_events"] != "signal_events_recorded_at" {
		t.Fatalf("common-view page scanned %d rows via %v; want the recorded-time walk", st.scanned, st.relations)
	}

	all := statement(url.Values{"limit": {"50"}})
	st = explain(t, pool, all.sql, all.args)
	t.Logf("unfiltered: scanned %d rows, access %v", st.scanned, st.relations)
	if _, joined := st.relations["signal_episodes"]; joined || st.scanned > maxScannedRows {
		t.Fatalf("an unfiltered page joined episodes or scanned %d rows: %v", st.scanned, st.relations)
	}
	asset := statement(url.Values{"asset_id": {"synthetic:BTC"}, "limit": {"50"}})
	st = explain(t, pool, asset.sql, asset.args)
	t.Logf("asset only: scanned %d rows, access %v", st.scanned, st.relations)
	if _, joined := st.relations["signal_episodes"]; joined || st.scanned > maxScannedRows {
		t.Fatalf("an asset-only page joined episodes or scanned %d rows: %v", st.scanned, st.relations)
	}

	// The measured alternative: the same page without signal_episodes_view.
	tx, err := admin.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '2s'; DROP INDEX arb.signal_episodes_view"); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			t.Logf("without signal_episodes_view: not measured (%s)", pgErr.Message)
			return
		}
		t.Fatal(err)
	}
	st = explain(t, tx, rare.sql, rare.args)
	t.Logf("rare view without signal_episodes_view: scanned %d rows, shared buffers hit %d read %d, access %v", st.scanned, st.hit, st.read, st.relations)
	if st.scanned <= maxScannedRows {
		t.Logf("note: without the index the page stayed within the bound")
	}
}
