package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestSendClassification(t *testing.T) {
	f := telegramtest.New()
	server := httptest.NewServer(f)
	defer server.Close()
	cfg := Config{Token: "42:" + strings.Repeat("x", 30), APIURL: server.URL, ErrorsHandler: NewErrorsHandler(slog.Default())}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		fault telegramtest.Fault
		kind  Kind
	}{
		{"lost", telegramtest.Fault{Lost: true}, Unknown}, {"rate", telegramtest.Fault{Status: 429, RetryAfter: 6}, RetryAfter}, {"revoked", telegramtest.Fault{Status: 401}, Halt}, {"wrong token", telegramtest.Fault{Status: 404}, Halt}, {"blocked", telegramtest.Fault{Status: 403}, Forbidden}, {"rights", telegramtest.Fault{Status: 400, Description: "not enough rights"}, Rejected}, {"server", telegramtest.Fault{Status: 500}, Unknown}, {"missing message id", telegramtest.Fault{Result: json.RawMessage("{}")}, Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.fault
			v.Method = "sendMessage"
			v.Description += " " + cfg.Token + " arbt_private https://example.invalid/private"
			f.Queue(v)
			_, err := c.SendMessage(context.Background(), 4, "hello")
			e := AsError(err)
			if err == nil || e.Kind != tc.kind {
				t.Fatalf("unexpected %v", e.Kind)
			}
			if e.Kind == RetryAfter && e.RetryAfter != 6*time.Second {
				t.Fatal("wrong retry")
			}
			if tc.name == "rights" && !e.RightsMissing() {
				t.Fatal("rights classification")
			}
			if strings.Contains(e.Reason(), "private") || strings.Contains(e.Error(), cfg.Token) {
				t.Fatal("sensitive description")
			}
		})
	}
	if id, err := c.SendMessage(context.Background(), 4, "hello"); err != nil || id < 1 {
		t.Fatal("success missing id")
	}
}

// A transport failure whose *url.Error carries the request URL (and so
// the token) reaches no error text, and is retried only when the request
// was never written.
func TestTokenRedaction(t *testing.T) {
	token := "42:" + strings.Repeat("x", 30)
	var errs bytes.Buffer
	cfg := Config{Token: token, APIURL: "http://127.0.0.1:9", ErrorsHandler: NewErrorsHandler(slog.New(slog.NewTextHandler(&errs, nil))),
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: r.URL.String(), Err: errors.New("dial tcp: connection refused")}
		})}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, sendErr := c.SendMessage(context.Background(), 4, "hello")
	if AsError(sendErr).Kind != Retry {
		t.Fatalf("dial failure classified %v", AsError(sendErr).Kind)
	}
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:9/bot"+token+"/getMe", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, rawErr := newHTTPClient(token, time.Second, time.Second, cfg.Transport, nil).Do(req)
	_, secret, _ := strings.Cut(token, ":")
	for _, text := range []string{sendErr.Error(), AsError(sendErr).Reason(), rawErr.Error(), errs.String()} {
		if strings.Contains(text, secret) {
			t.Fatalf("token in %q", text)
		}
	}
	if !strings.Contains(rawErr.Error(), "<token>") {
		t.Fatalf("transport error %q not redacted in place", rawErr)
	}
}

// WithDebug hands raw requests and responses (token, update texts) to a
// handler: the notifier must never enable it.
func TestNoDebugMode(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	self, err := filepath.Abs("telegram_test.go")
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || filepath.Ext(path) != ".go" {
			return nil
		}
		if abs, _ := filepath.Abs(path); abs == self {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(src, []byte("WithDebug")) {
			t.Errorf("%s uses WithDebug", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type discardUpdates struct{}

func (discardUpdates) Start(context.Context, StartCommand)         {}
func (discardUpdates) JoinRequest(context.Context, JoinRequest)    {}
func (discardUpdates) MemberChanged(context.Context, MemberChange) {}
func TestMalformedUpdateLog(t *testing.T) {
	f := telegramtest.New()
	server := httptest.NewServer(f)
	defer server.Close()
	f.Queue(telegramtest.Fault{Method: "getUpdates", Result: json.RawMessage(`[{"update_id":8,"message":{"text":"/start arbt_private","from":"malformed"}}]`)})
	var logs bytes.Buffer
	done := make(chan struct{}, 1)
	handler := NewErrorsHandler(slog.New(slog.NewJSONHandler(&logs, nil)))
	p, err := NewPoller(Config{Token: "42:" + strings.Repeat("x", 30), APIURL: server.URL, ErrorsHandler: func(err error) {
		handler(err)
		select {
		case done <- struct{}{}:
		default:
		}
	}}, discardUpdates{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { p.Run(ctx); close(ended) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		cancel()
		<-ended
		t.Fatal("no malformed update observed")
	}
	cancel()
	<-ended
	if strings.Contains(logs.String(), "private") || !strings.Contains(logs.String(), `"update_id":8`) {
		t.Fatal("unsafe or missing log record")
	}
}
func TestNegativeBoolean(t *testing.T) {
	f := telegramtest.New()
	server := httptest.NewServer(f)
	defer server.Close()
	c, _ := NewClient(Config{Token: "synthetic", APIURL: server.URL})
	for _, result := range []string{"false", "null"} {
		f.Queue(telegramtest.Fault{Method: "banChatMember", Result: json.RawMessage(result)})
		if err := c.Ban(context.Background(), 3, 4); err == nil {
			t.Fatal("missing confirmation accepted")
		}
	}
}

func TestNonJSONStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   Kind
	}{{401, Halt}, {404, Halt}, {403, Forbidden}, {502, Unknown}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte("arbt_private"))
		}))
		c, _ := NewClient(Config{Token: "synthetic", APIURL: server.URL})
		_, err := c.SendMessage(context.Background(), 3, "hello")
		server.Close()
		if err == nil || AsError(err).Kind != tc.kind || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected outcome for %d", tc.status)
		}
	}
}
