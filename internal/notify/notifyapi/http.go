package notifyapi

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
)

// handlerFunc serves an authenticated request; a returned error is
// answered by fail.
type handlerFunc func(w http.ResponseWriter, r *http.Request, p access.Principal) error

// apiError is a refusal with its client-facing reason.
type apiError struct {
	status int
	msg    string
	wait   time.Duration // Retry-After of a 429
}

func (e *apiError) Error() string { return e.msg }

func refuse(status int, msg string) error { return &apiError{status: status, msg: msg} }

func invalid(msg string) error { return refuse(http.StatusBadRequest, msg) }

var (
	errNotFound  = refuse(http.StatusNotFound, "not found")
	errForbidden = refuse(http.StatusForbidden, "not permitted")
)

func (a *API) handle(next handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := access.PrincipalFrom(r.Context())
		if !ok {
			// The routes are registered behind the access checks; anything
			// else is refused.
			writeError(w, http.StatusUnauthorized, "invalid credentials")
			return
		}
		if err := next(w, r, p); err != nil {
			a.fail(w, r, err)
		}
	})
}

// fail answers a refusal with its reason and everything else, a storage
// failure, with 503. Storage errors carry no secrets: only a token's hash
// ever reaches the database.
func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *apiError
	if errors.As(err, &refusal) {
		if refusal.wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(refusal.wait.Seconds()))))
		}
		writeError(w, refusal.status, refusal.msg)
		return
	}
	if r.Context().Err() == nil {
		a.Logger.Error("notify request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, "temporarily unavailable")
}

// spend takes one of the user's tokens from the limiter.
func spend(l *access.Limiter, p access.Principal) error {
	if ok, wait := l.Allow(p.UserID.String()); !ok {
		return &apiError{status: http.StatusTooManyRequests, msg: "request limit reached", wait: wait}
	}
	return nil
}

const maxBody = 16 << 10

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid("malformed request body")
	}
	return nil
}

func pathID(r *http.Request) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(r.PathValue("id")); err != nil {
		return id, errNotFound
	}
	return id, nil
}

// Page sizes of the lists.
const (
	defaultLimit = 50
	maxLimit     = 100
)

// pageParams reads limit and after; an empty parameter is absent, a
// repeated one is refused.
func pageParams(q url.Values) (limit int, after string, err error) {
	for _, name := range []string{"after", "limit"} {
		if len(q[name]) > 1 {
			return 0, "", invalid(name + " is repeated")
		}
	}
	limit = defaultLimit
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxLimit {
			return 0, "", invalid("limit must be an integer from 1 to 100")
		}
	}
	return limit, q.Get("after"), nil
}

// idPage reads the parameters of a list keyed by a numeric ID, newest
// first, whose token is the last ID of the previous page. A token only
// positions a page inside rows the caller may read anyway. The row limit
// is one more than the page, which tells whether another page exists.
func idPage(r *http.Request) (after pgtype.Int8, limit int, err error) {
	limit, token, err := pageParams(r.URL.Query())
	if err != nil || token == "" {
		return after, limit, err
	}
	id, err := strconv.ParseInt(token, 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != token {
		return after, 0, errPageToken
	}
	return pgtype.Int8{Int64: id, Valid: true}, limit, nil
}

var errPageToken = invalid("malformed page token")

// pageOf renders at most limit rows and the token of the next page, nil on
// the last one.
func pageOf[R, T any](rows []R, limit int, render func(R) T, token func(R) string) ([]T, *string) {
	out := make([]T, 0, min(len(rows), limit))
	for _, row := range rows[:min(len(rows), limit)] {
		out = append(out, render(row))
	}
	if len(rows) <= limit {
		return out, nil
	}
	next := token(rows[limit-1])
	return out, &next
}

// writeJSON always returns nil, so that a handler can end with it.
func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client is gone
	return nil
}

func writeError(w http.ResponseWriter, status int, msg string) {
	_ = writeJSON(w, status, map[string]string{"error": msg})
}

func textPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}

func intPtr(n pgtype.Int8) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
