package natsconn

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/mioxin/arb-info/internal/natsconn/natsconntest"
)

func TestRetry(t *testing.T) {
	timeout := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	cases := []struct {
		name string
		// ready is when the server answers, cancel when the process is
		// told to stop; 0 means never.
		ready, cancel time.Duration
		failure       error
		want          error
		took          time.Duration
	}{
		{name: "refused for several seconds", ready: 8 * time.Second, failure: nats.ErrNoServers, took: 8 * time.Second},
		{name: "no answer at first", ready: time.Second, failure: timeout, took: time.Second},
		{name: "never reachable", failure: nats.ErrNoServers, want: errLimit, took: limit},
		{name: "stopped while waiting", cancel: 1100 * time.Millisecond, failure: nats.ErrNoServers, want: context.Canceled, took: 1100 * time.Millisecond},
		{name: "wrong credentials", failure: nats.ErrAuthorization, want: nats.ErrAuthorization},
		{name: "lost after the connect", failure: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, want: syscall.ECONNRESET},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if c.cancel > 0 {
					time.AfterFunc(c.cancel, cancel)
				}
				start := time.Now()
				_, err := retry(ctx, func() (*nats.Conn, error) {
					if c.ready > 0 && time.Since(start) >= c.ready {
						return nil, nil
					}
					return nil, c.failure
				})
				if !errors.Is(err, c.want) {
					t.Errorf("error %v, want %v", err, c.want)
				}
				if c.want != nil && !errors.Is(err, c.failure) {
					t.Errorf("error %v hides the last failure %v", err, c.failure)
				}
				if took := time.Since(start); took != c.took {
					t.Errorf("took %v, want %v", took, c.took)
				}
			})
		})
	}
}

// serve answers the handshake of every client with reply, and each message it
// publishes and each subscription to "secret" with the refusal of the server.
func serve(l net.Listener, reply string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_, _ = fmt.Fprint(conn, "INFO {\"server_id\":\"test\",\"max_payload\":1048576,\"nonce\":\"n\"}\r\n")
			for lines := bufio.NewScanner(conn); lines.Scan(); {
				switch {
				case strings.HasPrefix(lines.Text(), "PING"):
					_, _ = fmt.Fprintf(conn, "%s\r\n", reply)
				case strings.HasPrefix(lines.Text(), "PUB "):
					_, _ = fmt.Fprint(conn, "-ERR 'Permissions Violation for Publish to \"x\"'\r\n")
				case strings.HasPrefix(lines.Text(), "SUB secret "):
					_, _ = fmt.Fprint(conn, "-ERR 'Permissions Violation for Subscription to \"secret\"'\r\n")
				}
			}
		}()
	}
}

func login(t *testing.T) Login { return Login{User: Engine, Seed: natsconntest.Seed(t)} }

// captureLog may be read once the connection is closed.
func captureLog(t *testing.T) *bytes.Buffer {
	var log bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })
	return &log
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestConnectWaitsForTheServer(t *testing.T) {
	l := listen(t)
	address := l.Addr().String()
	_ = l.Close()
	if _, err := nats.Connect("nats://" + address); !errors.Is(err, nats.ErrNoServers) {
		t.Fatalf("one attempt gives %v", err)
	}
	time.AfterFunc(2*interval, func() {
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Errorf("listen again: %v", err)
			return
		}
		t.Cleanup(func() { _ = l.Close() })
		go serve(l, "PONG")
	})
	nc, err := Connect(t.Context(), "nats://"+address, login(t))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if !nc.IsConnected() {
		t.Fatalf("returned before the connection exists: %v", nc.Status())
	}
}

// The DNS server never answers. A lookup outside the dial would take 10 s or
// more, whatever the timeout of the connection is.
func TestConnectBoundsTheLookup(t *testing.T) {
	saved := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = saved })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Connect(ctx, "nats://nats.invalid:4222", login(t), nats.Timeout(200*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Connect() = %v, want the end of the context", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("the attempt in progress took %v", took)
	}
}

func TestConnectFailsAtOnce(t *testing.T) {
	l := listen(t)
	go serve(l, "-ERR 'Authorization Violation'")
	for name, url := range map[string]string{
		"unknown key": "nats://" + l.Addr().String(),
		"bad URL":     "nats://127.0.0.1:port",
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			nc, err := Connect(t.Context(), url, login(t))
			if err == nil {
				nc.Close()
				t.Fatal("connected")
			}
			if errors.Is(err, errLimit) || time.Since(start) >= limit/2 {
				t.Fatalf("retried for %v: %v", time.Since(start), err)
			}
		})
	}
}

// A part of a bad seed must not get into a log.
func TestConnectNeedsAKey(t *testing.T) {
	seed := natsconntest.Seed(t)
	for name, bad := range map[string]string{"none": "", "cut": seed[:len(seed)-4], "no seed": "secret-text"} {
		t.Run(name, func(t *testing.T) {
			_, err := Connect(t.Context(), "nats://127.0.0.1:1", Login{User: Engine, Seed: bad})
			if err == nil || !strings.Contains(err.Error(), "NATS_NKEY_SEED") {
				t.Fatalf("Connect() = %v, want an error that names the variable", err)
			}
			if bad != "" && strings.Contains(err.Error(), bad) {
				t.Fatal("the error holds the key")
			}
		})
	}
}

// Publish succeeds although the server refuses the message.
func TestRefusalsAreCounted(t *testing.T) {
	l := listen(t)
	go serve(l, "PONG")
	nc, err := Connect(t.Context(), "nats://"+l.Addr().String(), login(t))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	const messages = 8
	for range messages {
		if err := nc.Publish("x", nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "every refusal", func() bool { return nc.Refused() == messages })
	if !nc.IsConnected() {
		t.Error("a refused message ended the connection")
	}
	if nc.Deaf() {
		t.Error("a refused message counts as a subscription")
	}
}

// A refused subscription stays dead until the client subscribes again, which
// it does when it reconnects.
func TestDeafUntilTheReconnect(t *testing.T) {
	log := captureLog(t)
	l := listen(t)
	go serve(l, "PONG")
	nc, err := Connect(t.Context(), "nats://"+l.Addr().String(), login(t), nats.ReconnectWait(time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if _, err := nc.SubscribeSync("open"); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil || nc.Deaf() {
		t.Fatalf("deaf without a refusal (%v)", err)
	}
	// Other lines use up the limit, as the attempts of an outage do. The one
	// line about the subscription must come nevertheless.
	const messages = 8
	for range messages {
		if err := nc.Publish("x", nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "refusals of the messages", func() bool { return nc.Refused() == messages })
	sub, err := nc.SubscribeSync("secret")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "refusal", nc.Deaf)
	if err := nc.ForceReconnect(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "refusal on the new connection", func() bool { return nc.Refused() == messages+2 && nc.Deaf() })
	if err := sub.Unsubscribe(); err != nil {
		t.Fatal(err)
	}
	if err := nc.ForceReconnect(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "end of the deafness", func() bool { return !nc.Deaf() && nc.IsConnected() })
	closed := make(chan struct{})
	nc.SetClosedHandler(func(*nats.Conn) { close(closed) })
	nc.Close()
	<-closed // the handlers before it have ended
	if n := strings.Count(log.String(), "Subscription to"); n != 2 {
		t.Errorf("%d lines about the refused subscription, want one for each connection:\n%s", n, log.String())
	}
}

// While the server does not know the key, for example between the steps of a
// change of keys, the service must keep trying: nats.go would give up after
// the second refusal.
func TestReconnectsWhenTheKeyIsKnownAgain(t *testing.T) {
	l := listen(t)
	const refusals = 4
	accepted := make(chan net.Conn, 1)
	go func() {
		for n := 0; ; n++ {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			reply := "PONG"
			if n > 0 && n <= refusals {
				reply = "-ERR 'Authorization Violation'"
			}
			one := &single{conn: conn}
			go serve(one, reply)
			if n == 0 {
				accepted <- conn
			}
		}
	}()
	nc, err := Connect(t.Context(), "nats://"+l.Addr().String(), login(t), nats.ReconnectWait(time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = (<-accepted).Close()
	waitFor(t, "the connection after the refusals", func() bool { return nc.Refused() == refusals && nc.IsConnected() })
}

// A server that came back without users refuses every key, and only the
// attempt to reconnect says so.
func TestSaysWhyItDoesNotReconnect(t *testing.T) {
	log := captureLog(t)
	l := listen(t)
	go func() {
		for n := 0; ; n++ {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if n == 0 {
				go serve(&single{conn: conn}, "PONG")
				continue
			}
			_, _ = fmt.Fprint(conn, "INFO {\"server_id\":\"test\",\"max_payload\":1048576}\r\n")
		}
	}()
	attempts := make(chan struct{}, 100)
	nc, err := Connect(t.Context(), "nats://"+l.Addr().String(), login(t), nats.ReconnectWait(time.Millisecond), nats.ReconnectJitter(0, 0),
		nats.CustomReconnectDelay(func(int) time.Duration { attempts <- struct{}{}; return time.Millisecond }))
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.ForceReconnect(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		<-attempts
	}
	closed := make(chan struct{})
	nc.SetClosedHandler(func(*nats.Conn) { close(closed) })
	nc.Close()
	<-closed // the handlers before it have ended
	if !strings.Contains(log.String(), nats.ErrNkeysNotSupported.Error()) {
		t.Fatalf("the log does not say why: %q", log.String())
	}
}

// single is a listener with one connection.
type single struct {
	net.Listener
	conn net.Conn
}

func (s *single) Accept() (net.Conn, error) {
	if s.conn == nil {
		return nil, net.ErrClosed
	}
	conn := s.conn
	s.conn = nil
	return conn, nil
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
	}
}
