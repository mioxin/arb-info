package access

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
)

// Cookie names: the __Host- prefix pins the cookie to this host over HTTPS,
// so a sibling subdomain cannot plant or overwrite it. The plain name is
// only for loopback QA without TLS.
const (
	SecureCookie   = "__Host-arb_session"
	InsecureCookie = "arb_session"
)

// HTTPConfig wires the access surface.
type HTTPConfig struct {
	Service  *Service
	Streams  *Streams
	ClientIP ClientIP
	// AuthLimit limits login and registration per client address; KeyLimit
	// limits key issuance (creation and rotation) per user; LoginFailures
	// limits failed logins per username and client address, so a guesser is
	// stopped without locking the account owner out elsewhere.
	AuthLimit     *Limiter
	KeyLimit      *Limiter
	LoginFailures *Limiter
	// RequestLimit limits the requests per user, apart for web sessions and
	// for keys; default 100 and then 10 a second. Every route with a login
	// counts, except those registered as exempt.
	RequestLimit *Limiter
	// Refused counts what the limits refused, see NewRefused.
	Refused *prometheus.CounterVec
	// InsecureCookies drops the Secure attribute (loopback QA only).
	InsecureCookies bool
	// ResolveView validates a preset and size and fills the defaults.
	ResolveView func(preset, size string) (string, string, error)
	Logger      *slog.Logger
}

type handler struct {
	HTTPConfig
	cookie string
	// exempt are the patterns that RequestLimit does not count; it is
	// complete before the first request.
	exempt map[string]bool
}

// The reasons of NewRefused.
const (
	refusedRequests       = "requests"        // RequestLimit
	refusedAccountStreams = "account_streams" // StreamsConfig.MaxPerUser
	refusedAllStreams     = "all_streams"     // StreamsConfig.MaxTotal
	refusedPasswordChecks = "password_checks" // Config.HashSlots
)

// NewRefused is the counter of refused requests, with every reason at 0.
func NewRefused() *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "arb_api_refused_total",
		Help: "Requests refused by a limit: of the user's requests, of the account's streams, of all streams of the process, or of password checks at the same time.",
	}, []string{"reason"})
	for _, reason := range []string{refusedRequests, refusedAccountStreams, refusedAllStreams, refusedPasswordChecks} {
		c.WithLabelValues(reason)
	}
	return c
}

type ctxKey struct{}

// PrincipalFrom returns the authenticated caller of a guarded request.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// Handler serves the auth, key, settings and admin endpoints and the
// routes of other packages, each behind its admission rule. Unsafe
// cross-origin browser requests are refused for every route. A route with
// no admission rule, an unknown scope or a pattern that conflicts with
// another panics.
func Handler(cfg HTTPConfig, routes ...Route) http.Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.RequestLimit == nil {
		cfg.RequestLimit = NewLimiter(100*time.Millisecond, 100)
	}
	if cfg.Refused == nil {
		cfg.Refused = NewRefused()
	}
	h := &handler{HTTPConfig: cfg, cookie: SecureCookie, exempt: map[string]bool{}}
	if cfg.InsecureCookies {
		h.cookie = InsecureCookie
	}
	mux := http.NewServeMux()
	// Taking access away must work while somebody else, with a stolen session
	// or a runaway tab, uses up the user's requests. The reads are exempt
	// because the page offers to end only what they have shown.
	exempt := func(pattern string, next http.HandlerFunc) {
		h.exempt[pattern] = true
		mux.HandleFunc(pattern, next)
	}
	mux.HandleFunc("POST /v1/auth/register", h.limitAuth(h.register))
	mux.HandleFunc("POST /v1/auth/login", h.limitAuth(h.login))
	exempt("POST /v1/auth/logout", h.session(h.logout))
	exempt("GET /v1/me", h.any(ScopeRead, h.me))

	exempt("GET /v1/keys", h.session(h.listKeys))
	mux.HandleFunc("POST /v1/keys", h.session(h.createKey))
	exempt("DELETE /v1/keys/{id}", h.session(h.revokeKey))
	mux.HandleFunc("POST /v1/keys/{id}/rotate", h.session(h.rotateKey))

	mux.HandleFunc("GET /v1/settings", h.any(ScopeRead, h.getSettings))
	mux.HandleFunc("PUT /v1/settings", h.any(ScopeSettings, h.putSettings))

	exempt("GET /v1/admin/invitations", h.admin(h.listInvitations))
	mux.HandleFunc("POST /v1/admin/invitations", h.admin(h.createInvitation))
	exempt("DELETE /v1/admin/invitations/{id}", h.admin(h.revokeInvitation))
	exempt("GET /v1/admin/users", h.admin(h.listUsers))
	mux.HandleFunc("PUT /v1/admin/users/{id}/grants/{scope}", h.admin(h.grant(true)))
	exempt("DELETE /v1/admin/users/{id}/grants/{scope}", h.admin(h.grant(false)))
	exempt("POST /v1/admin/users/{id}/disable", h.admin(h.disableUser))
	exempt("DELETE /v1/admin/keys/{id}", h.admin(h.adminRevokeKey))

	for _, rt := range routes {
		h.exempt[rt.Pattern] = rt.Exempt
		mux.Handle(rt.Pattern, h.guard(rt))
	}
	return http.NewCrossOriginProtection().Handler(mux)
}

type authed func(w http.ResponseWriter, r *http.Request, p Principal)

// authenticate reads the bearer key or, without an Authorization header,
// the session cookie. Credentials are never read from the query string. It
// also counts the request, which it can do only once the user is known.
//
// Sessions and keys count apart: a program that asks too often must not
// block the page on which its user would revoke the key.
func (h *handler) authenticate(w http.ResponseWriter, r *http.Request) (Principal, bool) {
	kind, token := Kind(0), ""
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, value, found := strings.Cut(auth, " ")
		if !found || !strings.EqualFold(scheme, "Bearer") {
			h.fail(w, r, ErrUnauthorized)
			return Principal{}, false
		}
		kind, token = KindKey, strings.TrimSpace(value)
	} else if c, err := r.Cookie(h.cookie); err == nil {
		kind, token = KindSession, c.Value
	} else {
		h.fail(w, r, ErrUnauthorized)
		return Principal{}, false
	}
	p, err := h.Service.Authenticate(r.Context(), kind, token)
	if err != nil {
		h.fail(w, r, err)
		return Principal{}, false
	}
	if h.exempt[r.Pattern] {
		return p, true
	}
	bucket := "session|" + p.UserID.String()
	if p.Kind == KindKey {
		bucket = "key|" + p.UserID.String()
	}
	if ok, wait := h.RequestLimit.Allow(bucket); !ok {
		h.Refused.WithLabelValues(refusedRequests).Inc()
		limited(w, wait)
		return Principal{}, false
	}
	return p, true
}

// any admits a session, or a key holding the api grant and scope.
func (h *handler) any(scope string, next authed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := h.authenticate(w, r)
		if !ok {
			return
		}
		if p.Kind == KindKey && (!p.HasGrant(GrantAPI) || !p.HasScope(scope)) {
			h.fail(w, r, ErrForbidden)
			return
		}
		next(w, r, p)
	}
}

// session admits only a web session: a key cannot manage keys or sessions,
// so a leaked key cannot mint keys that outlive its revocation.
func (h *handler) session(next authed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := h.authenticate(w, r)
		if !ok {
			return
		}
		if p.Kind != KindSession {
			h.fail(w, r, ErrForbidden)
			return
		}
		next(w, r, p)
	}
}

func (h *handler) admin(next authed) http.HandlerFunc {
	return h.session(func(w http.ResponseWriter, r *http.Request, p Principal) {
		if p.Role != RoleAdmin {
			h.fail(w, r, ErrForbidden)
			return
		}
		next(w, r, p)
	})
}

// data guards a data endpoint. Without explicit view parameters the
// caller's saved view applies. A stream is tracked, so a revocation closes
// it within the bound.
func (h *handler) data(next http.Handler, stream bool) http.HandlerFunc {
	return h.any(ScopeRead, func(w http.ResponseWriter, r *http.Request, p Principal) {
		q := r.URL.Query()
		if p.Preset != "" && q.Get("preset_version") == "" && q.Get("requested_quote") == "" {
			if preset, size, err := h.view(p); err == nil {
				q.Set("preset_version", preset)
				q.Set("requested_quote", size)
				r = r.Clone(r.Context())
				r.URL.RawQuery = q.Encode()
			}
		}
		ctx := withPrincipal(r.Context(), p)
		if !stream {
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		release, err := h.Streams.Track(p, cancel)
		if err != nil {
			reason, status, msg := refusedAccountStreams, http.StatusTooManyRequests, "too many open streams"
			if errors.Is(err, ErrAllStreams) { // not the client's fault
				reason, status, msg = refusedAllStreams, http.StatusServiceUnavailable, "the server has no free stream"
			}
			h.Refused.WithLabelValues(reason).Inc()
			w.Header().Set("Retry-After", "5")
			writeError(w, status, msg)
			return
		}
		defer release()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *handler) limitAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, wait := h.AuthLimit.Allow(h.ClientIP.Of(r)); !ok {
			limited(w, wait)
			return
		}
		next(w, r)
	}
}

func (h *handler) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Invitation string `json:"invitation"`
		Username   string `json:"username"`
		Password   string `json:"password"`
	}
	if !decode(w, r, &req) {
		return
	}
	id, err := h.Service.Register(r.Context(), req.Invitation, req.Username, req.Password)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"user_id": id.String()})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !loginShaped(req.Username, req.Password) {
		// No account can match, so there is nothing to count: limiter keys
		// stay bounded by the username pattern.
		h.fail(w, r, ErrUnauthorized)
		return
	}
	failures := strings.ToLower(req.Username) + "|" + h.ClientIP.Of(r)
	if blocked, wait := h.LoginFailures.Blocked(failures); blocked {
		limited(w, wait)
		return
	}
	sess, err := h.Service.Login(r.Context(), req.Username, req.Password)
	if errors.Is(err, ErrUnauthorized) {
		h.LoginFailures.Spend(failures)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.LoginFailures.Reset(failures)
	h.setCookie(w, sess.Token, sess.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]time.Time{"expires_at": sess.ExpiresAt})
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request, p Principal) {
	if err := h.Service.Logout(r.Context(), p); err != nil {
		h.fail(w, r, err)
		return
	}
	h.setCookie(w, "", time.Time{})
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) setCookie(w http.ResponseWriter, token string, expires time.Time) {
	c := &http.Cookie{
		Name: h.cookie, Value: token, Path: "/",
		HttpOnly: true, Secure: !h.InsecureCookies, SameSite: http.SameSiteStrictMode,
	}
	if token == "" {
		c.MaxAge = -1
	} else {
		c.Expires = expires
	}
	http.SetCookie(w, c)
}

func (h *handler) me(w http.ResponseWriter, _ *http.Request, p Principal) {
	writeJSON(w, http.StatusOK, map[string]any{
		"user_id": p.UserID.String(), "username": p.Username, "role": p.Role, "grants": p.Grants,
	})
}

type keyJSON struct {
	KeyID string `json:"key_id"`
	Key
}

func (h *handler) listKeys(w http.ResponseWriter, r *http.Request, p Principal) {
	keys, err := h.Service.ListKeys(r.Context(), p.UserID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]keyJSON, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyJSON{KeyID: k.ID.String(), Key: k})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) createKey(w http.ResponseWriter, r *http.Request, p Principal) {
	var req struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Scopes == nil {
		req.Scopes = []string{ScopeRead}
	}
	if ok, wait := h.KeyLimit.Allow(p.UserID.String()); !ok {
		limited(w, wait)
		return
	}
	key, err := h.Service.CreateKey(r.Context(), p, req.Name, req.Scopes)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, keyJSON{KeyID: key.ID.String(), Key: key})
}

func (h *handler) revokeKey(w http.ResponseWriter, r *http.Request, p Principal) {
	id, ok := h.pathID(w, r, "id")
	if !ok {
		return
	}
	h.done(w, r, h.Service.RevokeKey(r.Context(), p, id))
}

func (h *handler) rotateKey(w http.ResponseWriter, r *http.Request, p Principal) {
	id, ok := h.pathID(w, r, "id")
	if !ok {
		return
	}
	if ok, wait := h.KeyLimit.Allow(p.UserID.String()); !ok {
		limited(w, wait)
		return
	}
	key, err := h.Service.RotateKey(r.Context(), p, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, keyJSON{KeyID: key.ID.String(), Key: key})
}

type settingsJSON struct {
	PresetVersion  string `json:"preset_version"`
	RequestedQuote string `json:"requested_quote"`
}

func (h *handler) getSettings(w http.ResponseWriter, r *http.Request, p Principal) {
	preset, size, err := h.view(p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settingsJSON{PresetVersion: preset, RequestedQuote: size})
}

// view is the caller's saved view, or the default when none is saved or
// the saved one left the topology.
func (h *handler) view(p Principal) (string, string, error) {
	if preset, size, err := h.ResolveView(p.Preset, p.Size); err == nil {
		return preset, size, nil
	}
	return h.ResolveView("", "")
}

func (h *handler) putSettings(w http.ResponseWriter, r *http.Request, p Principal) {
	var req settingsJSON
	if !decode(w, r, &req) {
		return
	}
	if req.PresetVersion == "" || req.RequestedQuote == "" {
		h.fail(w, r, ErrInvalid)
		return
	}
	preset, size, err := h.ResolveView(req.PresetVersion, req.RequestedQuote)
	if err != nil {
		writeError(w, http.StatusBadRequest, "unknown preset or size")
		return
	}
	if err := h.Service.PutSettings(r.Context(), p, preset, size); err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settingsJSON{PresetVersion: preset, RequestedQuote: size})
}

func (h *handler) createInvitation(w http.ResponseWriter, r *http.Request, p Principal) {
	var req struct {
		Role       string   `json:"role"`
		Grants     []string `json:"grants"`
		TTLSeconds int64    `json:"ttl_seconds"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.TTLSeconds <= 0 || req.TTLSeconds > int64(MaxInvitationTTL/time.Second) {
		h.fail(w, r, ErrInvalid)
		return
	}
	inv, err := h.Service.CreateInvitation(r.Context(), p.UserID, req.Role, req.Grants, time.Duration(req.TTLSeconds)*time.Second)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"invitation_id": inv.ID.String(), "invitation": inv.Token, "expires_at": inv.ExpiresAt,
	})
}

func (h *handler) listInvitations(w http.ResponseWriter, r *http.Request, _ Principal) {
	invs, err := h.Service.ListInvitations(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, invs)
}

func (h *handler) revokeInvitation(w http.ResponseWriter, r *http.Request, p Principal) {
	id, ok := h.pathID(w, r, "id")
	if !ok {
		return
	}
	h.done(w, r, h.Service.RevokeInvitation(r.Context(), p.UserID, id))
}

func (h *handler) listUsers(w http.ResponseWriter, r *http.Request, _ Principal) {
	users, err := h.Service.ListUsers(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (h *handler) grant(on bool) authed {
	return func(w http.ResponseWriter, r *http.Request, p Principal) {
		id, ok := h.pathID(w, r, "id")
		if !ok {
			return
		}
		h.done(w, r, h.Service.SetGrant(r.Context(), p.UserID, id, r.PathValue("scope"), on))
	}
}

func (h *handler) disableUser(w http.ResponseWriter, r *http.Request, p Principal) {
	id, ok := h.pathID(w, r, "id")
	if !ok {
		return
	}
	h.done(w, r, h.Service.DisableUser(r.Context(), p.UserID, id))
}

func (h *handler) adminRevokeKey(w http.ResponseWriter, r *http.Request, p Principal) {
	id, ok := h.pathID(w, r, "id")
	if !ok {
		return
	}
	h.done(w, r, h.Service.AdminRevokeKey(r.Context(), p.UserID, id))
}

func (h *handler) pathID(w http.ResponseWriter, r *http.Request, name string) (pgtype.UUID, bool) {
	var id pgtype.UUID
	if err := id.Scan(r.PathValue(name)); err != nil {
		h.fail(w, r, ErrNotFound)
		return id, false
	}
	return id, true
}

func (h *handler) done(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// fail maps a domain error to its status. A storage failure is 503, never
// 401: a database blip must not look like a revoked credential. Errors never
// carry secrets, so they are safe to log.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, msg := http.StatusServiceUnavailable, "temporarily unavailable"
	switch {
	case errors.Is(err, ErrUnauthorized):
		status, msg = http.StatusUnauthorized, "invalid credentials"
	case errors.Is(err, ErrForbidden):
		status, msg = http.StatusForbidden, "not permitted"
	case errors.Is(err, ErrNotFound):
		status, msg = http.StatusNotFound, "not found"
	case errors.Is(err, ErrInvalid):
		status, msg = http.StatusBadRequest, "invalid request"
	case errors.Is(err, ErrInvitation):
		status, msg = http.StatusConflict, "invitation is not usable"
	case errors.Is(err, ErrUsername):
		status, msg = http.StatusConflict, "username is taken"
	case errors.Is(err, ErrLimit):
		status, msg = http.StatusConflict, "key limit reached"
	case errors.Is(err, ErrLastAdmin):
		status, msg = http.StatusConflict, "the last active admin cannot be disabled"
	case errors.Is(err, ErrBusy):
		w.Header().Set("Retry-After", "1")
		h.Refused.WithLabelValues(refusedPasswordChecks).Inc()
		h.Logger.Warn("password checks are saturated; request refused", "method", r.Method, "path", r.URL.Path)
	default:
		w.Header().Set("Retry-After", "1")
		if r.Context().Err() == nil {
			h.Logger.Error("access request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		}
	}
	writeError(w, status, msg)
}

func limited(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	writeError(w, http.StatusTooManyRequests, "request limit reached")
}

const maxBody = 16 << 10

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "malformed request body")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
