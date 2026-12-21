package telegram

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// callRecord is what the transport observed for one Bot API call.
type callRecord struct {
	mu     sync.Mutex
	wrote  bool // the request was (at least partly) written to the server
	status int  // the HTTP status of the response, 0 for none
}

type callView struct {
	wrote  bool
	status int
}

func (r *callRecord) snapshot() callView {
	r.mu.Lock()
	defer r.mu.Unlock()
	return callView{wrote: r.wrote, status: r.status}
}

type callRecordKey struct{}

func withCallRecord(ctx context.Context, r *callRecord) context.Context {
	return context.WithValue(ctx, callRecordKey{}, r)
}

// httpClient is the library's HttpClient: it records whether each request
// was written (httptrace WroteRequest) and its response status into the
// call record of the request's context, and it redacts the token from
// every transport error.
type httpClient struct {
	c *http.Client
	r redactor
	// lastOK is the Unix millisecond time of the last 2xx response.
	lastOK *atomic.Int64
}

func newHTTPClient(token string, timeout, idle time.Duration, rt http.RoundTripper, lastOK *atomic.Int64) *httpClient {
	if rt == nil {
		rt = &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			IdleConnTimeout:       idle,
			MaxIdleConnsPerHost:   8,
			ExpectContinueTimeout: time.Second,
		}
	}
	return &httpClient{
		c: &http.Client{
			Timeout:   timeout,
			Transport: rt,
			// The Bot API never redirects; a redirect would resend the token.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		r:      redactor{token: token},
		lastOK: lastOK,
	}
}

func (h *httpClient) Do(req *http.Request) (*http.Response, error) {
	rec, _ := req.Context().Value(callRecordKey{}).(*callRecord)
	if rec != nil {
		trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
			rec.mu.Lock()
			rec.wrote = true
			rec.mu.Unlock()
		}}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	}
	resp, err := h.c.Do(req)
	if err != nil {
		return nil, &transportError{msg: h.r.redact(err.Error()), canceled: errors.Is(err, context.Canceled)}
	}
	if rec != nil {
		rec.mu.Lock()
		rec.status = resp.StatusCode
		rec.mu.Unlock()
	}
	if h.lastOK != nil && resp.StatusCode/100 == 2 {
		h.lastOK.Store(time.Now().UnixMilli())
	}
	return resp, nil
}

// transportError is a failed HTTP exchange with the token redacted. It
// keeps context cancellation visible to errors.Is, which the library's
// poller uses to stop.
type transportError struct {
	msg      string
	canceled bool
}

func (e *transportError) Error() string { return e.msg }

func (e *transportError) Is(target error) bool {
	return e.canceled && target == context.Canceled
}

// redactor removes the bot token from text.
type redactor struct{ token string }

func (r redactor) redact(s string) string {
	if r.token == "" {
		return s
	}
	s = strings.ReplaceAll(s, r.token, "<token>")
	// The secret part alone, should anything split it from the bot ID.
	if _, secret, ok := strings.Cut(r.token, ":"); ok && secret != "" {
		s = strings.ReplaceAll(s, secret, "<token>")
	}
	return s
}
