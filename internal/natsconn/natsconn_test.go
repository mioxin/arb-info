package natsconn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"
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

// serve answers the handshake of every client with reply.
func serve(l net.Listener, reply string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_, _ = fmt.Fprint(conn, "INFO {\"server_id\":\"test\",\"max_payload\":1048576}\r\n")
			for lines := bufio.NewScanner(conn); lines.Scan(); {
				if strings.HasPrefix(lines.Text(), "PING") {
					_, _ = fmt.Fprintf(conn, "%s\r\n", reply)
				}
			}
		}()
	}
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
	nc, err := Connect(t.Context(), "nats://"+address)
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
	_, err := Connect(ctx, "nats://nats.invalid:4222", nats.Timeout(200*time.Millisecond))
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
		"wrong credentials": "nats://user:wrong@" + l.Addr().String(),
		"bad URL":           "nats://127.0.0.1:port",
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			nc, err := Connect(t.Context(), url)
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
