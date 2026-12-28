// Package natsconn makes the first connection of a process to NATS.
package natsconn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	// limit is for one connection. The HTTP server does not run yet, so
	// the engine with its two connections must stay well below the 60 s
	// after which the liveness probe of the charts kills the process.
	limit    = 10 * time.Second
	interval = 250 * time.Millisecond
)

var errLimit = fmt.Errorf("not reachable within %v", limit)

// Connect is nats.Connect that tries again, for at most limit, while the
// server is not reachable: a cluster refuses the connections of a new pod
// until its policy controller knows the pod. Any other error, such as wrong
// credentials, is final. The end of ctx ends the wait, at the latest when the
// dial in progress ends (nats.DefaultTimeout).
//
// SkipHostLookup leaves the name to that dial: the lookup of nats.go before
// it has no time limit, so a silent DNS server would hold up the start.
//
// nats.RetryOnFailedConnect does not fit: it returns before a connection
// exists, also retries wrong credentials, and its interval would apply to
// every later reconnect as well.
func Connect(ctx context.Context, url string, options ...nats.Option) (*nats.Conn, error) {
	options = append([]nats.Option{nats.SkipHostLookup()}, options...)
	return retry(ctx, func() (*nats.Conn, error) { return nats.Connect(url, options...) })
}

func retry(ctx context.Context, connect func() (*nats.Conn, error)) (*nats.Conn, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errLimit)
	defer cancel()
	for attempt := 1; ; attempt++ {
		nc, err := connect()
		if err == nil || !unreachable(err) {
			return nc, err
		}
		if attempt == 1 {
			slog.Warn("NATS not reachable yet; trying again", "limit", limit, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", context.Cause(ctx), err)
		case <-time.After(interval):
		}
	}
}

// unreachable reports whether no connection was made at all. nats.go
// replaces a refused connection by ErrNoServers.
func unreachable(err error) bool {
	op, ok := errors.AsType[*net.OpError](err)
	return errors.Is(err, nats.ErrNoServers) || ok && op.Op == "dial"
}
