package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/api/apidb"
	"github.com/mioxin/arb-info/internal/pricing"
	"github.com/mioxin/arb-info/internal/signals"
)

// History page sizes.
const (
	defaultHistoryLimit = 50
	maxHistoryLimit     = 100
	// maxFilterLength bounds the text filters; longer values match nothing.
	maxFilterLength = 128
	maxMillis       = 1<<53 - 1
)

// LogPoolConfig derives the pool of the long lists, signal history and
// notify deliveries, from the API's pool settings. They get their own
// small pool, so they cannot starve the credential checks. Every call is
// planned with its own filter values: only then do ListHistory's optional
// filters fold away and PostgreSQL choose between the recorded-time walk
// and a rare view's episodes. A statement is bounded like a request.
func LogPoolConfig(base *pgxpool.Config) *pgxpool.Config {
	c := base.Copy()
	c.MaxConns = 4
	if c.ConnConfig.RuntimeParams == nil {
		c.ConnConfig.RuntimeParams = map[string]string{}
	}
	c.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
	c.ConnConfig.RuntimeParams["statement_timeout"] = "5s"
	return c
}

// HistoryStore reads retained signal changes; *apidb.Queries implements it.
type HistoryStore interface {
	ListHistory(ctx context.Context, arg apidb.ListHistoryParams) ([]apidb.ListHistoryRow, error)
}

// History serves GET /v1/history: the retained signal revisions and
// withdrawals, newest first, in pages of at most 100. The keyset order
// (recorded_at, episode_id, revision) is total and immutable, so paging
// never returns a change twice. recorded_at is the writer's transaction
// start and several engines write history, so a change committed during a
// pass may land on either side of a token: history is not a tail, and live
// changes come from the stream.
type History struct {
	store  HistoryStore
	logger *slog.Logger
}

// NewHistory serves the history of store.
func NewHistory(store HistoryStore, logger *slog.Logger) *History {
	if logger == nil {
		logger = slog.Default()
	}
	return &History{store: store, logger: logger}
}

type historyPage struct {
	Changes []json.RawMessage `json:"changes"`
	Next    *string           `json:"next"`
}

func (h *History) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	params, limit, msg := historyParams(r.URL.Query())
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	// One row more than the page tells whether another page exists.
	params.RowLimit = int32(limit + 1)
	rows, err := h.store.ListHistory(r.Context(), params)
	if err != nil {
		if r.Context().Err() == nil {
			h.logger.Error("history read failed", "error", err)
		}
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "temporarily unavailable")
		return
	}
	page := historyPage{Changes: make([]json.RawMessage, 0, min(len(rows), limit))}
	for i, row := range rows {
		if i == limit {
			last := rows[limit-1]
			next := historyCursor{RecordedAt: last.RecordedAt.Time, EpisodeID: last.EpisodeID, Revision: last.Revision}.encode()
			page.Next = &next
			break
		}
		page.Changes = append(page.Changes, row.Payload)
	}
	writeJSON(w, http.StatusOK, page)
}

// historyParams validates the query. An empty parameter is absent; a
// repeated one is refused. It returns a client-facing message on error.
func historyParams(q url.Values) (apidb.ListHistoryParams, int, string) {
	var p apidb.ListHistoryParams
	for _, name := range []string{"after", "limit", "preset_version", "requested_quote", "asset_id", "from_ms", "to_ms"} {
		if len(q[name]) > 1 {
			return p, 0, name + " is repeated"
		}
	}
	limit := defaultHistoryLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxHistoryLimit {
			return p, 0, "limit must be an integer from 1 to 100"
		}
		limit = n
	}
	if v := q.Get("after"); v != "" {
		c, err := decodeCursor(v)
		if err != nil {
			return p, 0, "malformed history token"
		}
		p.AfterAt = pgtype.Timestamptz{Time: c.RecordedAt, Valid: true}
		p.AfterEpisode = pgtype.Text{String: c.EpisodeID, Valid: true}
		p.AfterRevision = pgtype.Int8{Int64: c.Revision, Valid: true}
	}
	if v := q.Get("preset_version"); v != "" {
		if len(v) > maxFilterLength {
			return p, 0, "preset_version is too long"
		}
		p.PresetVersion = pgtype.Text{String: v, Valid: true}
	}
	if v := q.Get("requested_quote"); v != "" {
		if len(v) > maxFilterLength {
			return p, 0, "requested_quote is too long"
		}
		canon, err := pricing.CanonicalPositive(v)
		if err != nil {
			return p, 0, "requested_quote must be a positive decimal"
		}
		p.RequestedQuote = pgtype.Text{String: canon, Valid: true}
	}
	if v := q.Get("asset_id"); v != "" {
		if len(v) > maxFilterLength {
			return p, 0, "asset_id is too long"
		}
		partition, err := signals.Partition(v)
		if err != nil {
			return p, 0, "asset_id is invalid"
		}
		p.Partition = pgtype.Text{String: partition, Valid: true}
	}
	from, ok := millis(q.Get("from_ms"))
	if !ok {
		return p, 0, "from_ms must be Unix milliseconds"
	}
	to, ok := millis(q.Get("to_ms"))
	if !ok {
		return p, 0, "to_ms must be Unix milliseconds"
	}
	if from != nil && to != nil && *from > *to {
		return p, 0, "from_ms is after to_ms"
	}
	// Both bounds are inclusive milliseconds of the recorded time.
	if from != nil {
		p.FromAt = pgtype.Timestamptz{Time: time.UnixMilli(*from).UTC(), Valid: true}
	}
	if to != nil {
		p.ToAt = pgtype.Timestamptz{Time: time.UnixMilli(*to + 1).UTC(), Valid: true}
	}
	return p, limit, ""
}

// millis parses an optional Unix-millisecond parameter.
func millis(v string) (*int64, bool) {
	if v == "" {
		return nil, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > maxMillis {
		return nil, false
	}
	return &n, true
}
