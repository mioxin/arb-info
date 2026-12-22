package access

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRouteWithoutAdmissionRulePanics(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for name, rt := range map[string]Route{
		"zero auth":     {Pattern: "GET /x", Handler: ok},
		"unknown scope": {Pattern: "GET /x", Auth: AuthAny("admin"), Handler: ok},
		"no handler":    {Pattern: "GET /x", Auth: AuthPublic},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: registered", name)
				}
			}()
			Handler(HTTPConfig{}, rt)
		}()
	}
}

func TestRoutesAreGuarded(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := Handler(HTTPConfig{},
		Route{Pattern: "GET /v1/open", Auth: AuthPublic, Handler: ok},
		Route{Pattern: "GET /v1/session", Auth: AuthSession, Handler: ok},
		Route{Pattern: "GET /v1/admin/x", Auth: AuthAdmin, Handler: ok},
		Route{Pattern: "GET /v1/any", Auth: AuthAny(ScopeRead), Handler: ok},
		Route{Pattern: "GET /v1/data", Auth: AuthData, Handler: ok},
		Route{Pattern: "GET /v1/stream", Auth: AuthStream, Handler: ok},
	)
	for path, want := range map[string]int{
		"/v1/open": http.StatusOK, "/v1/session": http.StatusUnauthorized, "/v1/admin/x": http.StatusUnauthorized,
		"/v1/any": http.StatusUnauthorized, "/v1/data": http.StatusUnauthorized, "/v1/stream": http.StatusUnauthorized,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("GET %s without credentials: %d, want %d", path, w.Code, want)
		}
	}
	// A malformed Authorization header is refused before any lookup.
	r := httptest.NewRequest("GET", "/v1/any", nil)
	r.Header.Set("Authorization", "Basic x")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("basic auth: %d", w.Code)
	}
}
