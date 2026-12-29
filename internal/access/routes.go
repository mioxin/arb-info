package access

import (
	"fmt"
	"net/http"
)

// Auth is the admission rule of a route registered from another package.
// Its zero value admits nobody: Handler panics on it, so a route cannot
// become public by omission.
type Auth struct {
	kind  authKind
	scope string
}

type authKind int

const (
	authUnset authKind = iota
	authPublic
	authSession
	authAdmin
	authAny
	authData
	authStream
)

// The admission rules. An authenticated handler finds its caller with
// PrincipalFrom.
var (
	// AuthPublic admits everyone, without credentials.
	AuthPublic = Auth{kind: authPublic}
	// AuthSession admits only a web session.
	AuthSession = Auth{kind: authSession}
	// AuthAdmin admits only an admin's web session.
	AuthAdmin = Auth{kind: authAdmin}
	// AuthData admits a session, or a key with the api grant and the read
	// scope; without view parameters the caller's saved view is applied.
	AuthData = Auth{kind: authData}
	// AuthStream is AuthData for a long-lived stream: it counts against the
	// caller's stream limit and its context is cancelled with a closing
	// cause when the caller's access ends.
	AuthStream = Auth{kind: authStream}
)

// AuthAny admits a session, or a key holding the api grant and scope.
func AuthAny(scope string) Auth { return Auth{kind: authAny, scope: scope} }

// Route is one endpoint served behind the access checks. Pattern is an
// http.ServeMux pattern with its method, such as "GET /v1/presets".
type Route struct {
	Pattern string
	Auth    Auth
	Handler http.Handler
	// Exempt keeps the route out of the limit of requests per user. It is for
	// routes that take access away and for the reads that they need. Nothing
	// else limits them, so each must stay short: ADR 0067 has the cost.
	Exempt bool
}

// guard wraps a route's handler in its admission rule.
func (h *handler) guard(rt Route) http.Handler {
	if rt.Handler == nil {
		panic(fmt.Sprintf("access: route %q has no handler", rt.Pattern))
	}
	next := func(w http.ResponseWriter, r *http.Request, p Principal) {
		rt.Handler.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), p)))
	}
	switch rt.Auth.kind {
	case authPublic:
		return rt.Handler
	case authSession:
		return h.session(next)
	case authAdmin:
		return h.admin(next)
	case authAny:
		if !validScope(rt.Auth.scope) {
			panic(fmt.Sprintf("access: route %q has unknown scope %q", rt.Pattern, rt.Auth.scope))
		}
		return h.any(rt.Auth.scope, next)
	case authData:
		return h.data(rt.Handler, false)
	case authStream:
		return h.data(rt.Handler, true)
	default:
		panic(fmt.Sprintf("access: route %q has no admission rule", rt.Pattern))
	}
}
